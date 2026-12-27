package controller

// The realm of an Organization (ADR-0050).
//
// Every Organization has a Keycloak realm of its own, named after its slug.
// The applications the Organization buys sign their users in there, and the
// realm sends each of them on to the Sovereign's realm to prove who they are.
// This file brings one realm to its wanted state and reads that state back:
//
//   - A pass looks at each piece and writes only what differs. The realm is
//     whole when a pass had nothing to write. A pass that wrote is followed by
//     a second one, so "Ready" is always something that was read.
//   - Creation and repair are the same path: a realm that was half made by a
//     pass that failed is completed by the next one, piece by piece.
//   - Only the people of the Organization's roster have an account. A person
//     the Sovereign knows but the roster does not is refused at the first
//     sign-in; a person who leaves the roster loses the account.
//
// Two service accounts are used, each with the least that does the work: one
// of realm `master` that may create realms and administers only those it
// created, and the controller's own of the Sovereign's realm, which keeps the
// client the new realm signs in with.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

const (
	// The groups of an Organization's realm: what the applications' own roles
	// are mapped from. The names are part of the applications' contract.
	realmGroupAdmins  = "org-admins"
	realmGroupOps     = "org-ops"
	realmGroupViewers = "org-viewers"

	// brokerAlias names the Sovereign's realm as the realm's identity provider.
	brokerAlias = "sovereign-broker"

	// registrarClientID is the client the SSO bridge registers the
	// Organization's applications with: it reaches this one realm.
	registrarClientID = "application-registrar"

	// organizationAttribute marks a broker client in the Sovereign's realm as
	// this controller's, with the Organization it belongs to. A client of that
	// name without the mark is somebody else's: it is neither taken over nor
	// deleted.
	organizationAttribute = "openova.organization"

	// registrarVersionAttribute holds, on the registrar client, the version of
	// the stored copy of its secret and a fingerprint of the secret.
	registrarVersionAttribute = "openova.registrar-secret-version"

	// brokerMarkerKey holds, in the provider's configuration, which client and
	// which secret it was written with: Keycloak answers the secret masked.
	brokerMarkerKey = "openovaBrokerSecret"
)

// realmGroups are the groups every Organization's realm holds.
var realmGroups = []string{realmGroupAdmins, realmGroupOps, realmGroupViewers}

// registrarRoles are the roles of client realm-management the registrar holds:
// what registering a client takes, and nothing about people.
var registrarRoles = []string{"manage-clients", "query-clients", "view-clients", "view-realm"}

// errRealmNotOurs marks a realm that exists but was made by another
// administrator: the controller's account has no right on it.
var errRealmNotOurs = errors.New("the realm exists and was made by another administrator: it is left as it is")

// OrganizationRealm is the wanted state of one Organization's realm.
type OrganizationRealm struct {
	// Slug names the realm.
	Slug string
	// DisplayName is what a sign-in page calls the Organization.
	DisplayName string
	// Members are the people who may sign in, each with one group.
	Members []RealmMember
	// OwnSignInFlow is true when a realm profile keeps the browser flow
	// (ApplyRealmProfile); the realm's standard one is then not bound.
	OwnSignInFlow bool
}

// RealmMember is one person of the Organization's roster.
type RealmMember struct {
	Email string
	Group string
}

// OrganizationRealms keeps the realms of the Organizations.
type OrganizationRealms interface {
	// EnsureRealm brings the realm to its wanted state and returns its name
	// only when the whole of it was read back.
	EnsureRealm(ctx context.Context, want OrganizationRealm) (realmName string, err error)

	// DeleteRealm removes the realm with every account in it, the client it
	// signed in with and the stored secret. What is already gone is a success.
	DeleteRealm(ctx context.Context, slug string) error

	// ApplyRealmProfile gives the realm the client profiles, the client
	// policies and the browser flow of a realm profile.
	ApplyRealmProfile(ctx context.Context, realm string, p RealmProfile) error
}

// RegistrarSecrets stores the secret of each realm's registrar client where
// the SSO bridge reads it. The controller can write and delete, never read.
type RegistrarSecrets interface {
	// Version is the live version of the stored secret, "" when there is none.
	Version(ctx context.Context, slug string) (string, error)
	// Put stores the client and its secret and returns the new version.
	Put(ctx context.Context, slug, clientID, secret string) (version string, err error)
	// Delete removes every version. An absent one is a success.
	Delete(ctx context.Context, slug string) error
}

// LiveOrganizationRealms keeps the realms on the Sovereign's Keycloak.
type LiveOrganizationRealms struct {
	// master signs in to realm master as the client that may create realms.
	master *LiveKeycloak
	// sovereign signs in to the Sovereign's realm.
	sovereign *LiveKeycloak
	secrets   RegistrarSecrets
	// publicURL is the address a browser reaches Keycloak at.
	publicURL string
}

// NewLiveOrganizationRealms constructs a LiveOrganizationRealms. The secret of
// the master client is read from secretFile at each sign-in, so a rotated one
// is taken up without a restart.
func NewLiveOrganizationRealms(sovereign *LiveKeycloak, clientID, secretFile, publicURL string, secrets RegistrarSecrets) *LiveOrganizationRealms {
	master := NewLiveKeycloak(sovereign.addr, "master", clientID, "")
	master.secretFile = secretFile
	return &LiveOrganizationRealms{
		master:    master,
		sovereign: sovereign,
		secrets:   secrets,
		publicURL: strings.TrimRight(publicURL, "/"),
	}
}

// realmMembers reads the roster into the realm's members: one entry per
// person, in the group of the strongest role the roster gives.
func realmMembers(org *orgapi.Organization) []RealmMember {
	var out []RealmMember
	at := map[string]int{}
	for _, o := range org.Spec.Owners {
		email := strings.ToLower(strings.TrimSpace(o.Email))
		if email == "" {
			continue
		}
		group := groupOfRole(o.Role)
		i, known := at[email]
		if !known {
			at[email] = len(out)
			out = append(out, RealmMember{Email: email, Group: group})
			continue
		}
		if slices.Index(realmGroups, group) < slices.Index(realmGroups, out[i].Group) {
			out[i].Group = group
		}
	}
	return out
}

// groupOfRole maps a roster role to the realm's group. An unknown role gets
// the least.
func groupOfRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "owner", "admin":
		return realmGroupAdmins
	case "developer":
		return realmGroupOps
	}
	return realmGroupViewers
}

// Partners is the Keycloak side of the PartnerClient reconciler: a partner's
// client lies in the Organization's realm, so it is written with the sign-in
// that administers that realm.
func (l *LiveOrganizationRealms) Partners() PartnerKeycloak { return l.master }

// ApplyRealmProfile gives the realm a realm profile, with the account that
// made the realm.
func (l *LiveOrganizationRealms) ApplyRealmProfile(ctx context.Context, realm string, p RealmProfile) error {
	return l.master.ApplyRealmProfile(ctx, realm, p)
}

// nameAllowed refuses the realms that are the Sovereign's own.
func (l *LiveOrganizationRealms) nameAllowed(slug string) error {
	if slug == "" || slug == "master" || slug == l.sovereign.realm {
		return fmt.Errorf("realm %q: the name is not an Organization's", slug)
	}
	return nil
}

func brokerClientID(slug string) string { return slug + "-broker" }

// EnsureRealm runs passes over the realm until one finds nothing to write.
func (l *LiveOrganizationRealms) EnsureRealm(ctx context.Context, want OrganizationRealm) (string, error) {
	if err := l.nameAllowed(want.Slug); err != nil {
		return "", err
	}
	wrote, err := l.pass(ctx, want)
	if err != nil {
		return "", fmt.Errorf("realm %s: %w", want.Slug, err)
	}
	if len(wrote) == 0 {
		return want.Slug, nil
	}
	if wrote, err = l.pass(ctx, want); err != nil {
		return "", fmt.Errorf("realm %s: %w", want.Slug, err)
	}
	if len(wrote) > 0 {
		return "", fmt.Errorf("realm %s: still differs after it was written: %s", want.Slug, strings.Join(wrote, ", "))
	}
	return want.Slug, nil
}

// realmPass is one look at every piece of one realm.
type realmPass struct {
	*LiveOrganizationRealms
	want         OrganizationRealm
	base         string // the realm's path below /admin/realms/
	masterTok    string
	sovereignTok string

	groupIDs       map[string]string
	firstLoginFlow string
	broker         clientSecret

	piece string
	wrote []string
}

// clientSecret is a confidential client with the secret Keycloak holds for it.
type clientSecret struct {
	id, secret string
}

// mark names the client and a fingerprint of the secret, never the secret.
func (c clientSecret) mark() string { return c.id + ":" + fingerprint(c.secret) }

func fingerprint(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:6])
}

// pass looks at each piece once and returns the pieces it wrote.
func (l *LiveOrganizationRealms) pass(ctx context.Context, want OrganizationRealm) ([]string, error) {
	p := &realmPass{LiveOrganizationRealms: l, want: want, base: url.PathEscape(want.Slug), groupIDs: map[string]string{}}
	steps := []struct {
		piece string
		run   func(context.Context) error
	}{
		{"settings", p.settings},
		{"user profile", p.userProfile},
		{"groups", p.groups},
		{"client scopes", p.clientScopes},
		{"sign-in flow", p.signInFlow},
		{"first sign-in flow", p.firstSignInFlow},
		{"broker client", p.brokerClient},
		{"identity provider", p.identityProvider},
		{"members", p.members},
		{"registrar client", p.registrarClient},
	}
	var err error
	if p.sovereignTok, err = l.sovereign.serviceAccountToken(ctx); err != nil {
		return nil, fmt.Errorf("sign-in to the Sovereign's realm: %w", err)
	}
	if p.masterTok, err = l.master.serviceAccountToken(ctx); err != nil {
		return nil, fmt.Errorf("sign-in to realm master: %w", err)
	}
	for _, s := range steps {
		p.piece = s.piece
		if err := s.run(ctx); err != nil {
			return nil, fmt.Errorf("%s: %w", s.piece, err)
		}
	}
	return p.wrote, nil
}

// changed notes that the present piece was written.
func (p *realmPass) changed() {
	if !slices.Contains(p.wrote, p.piece) {
		p.wrote = append(p.wrote, p.piece)
	}
}

func (p *realmPass) get(ctx context.Context, path string, out any) error {
	return p.master.adminGet(ctx, p.masterTok, p.base+path, out)
}

// write sends one change to the realm and notes it.
func (p *realmPass) write(ctx context.Context, method, path string, in any) error {
	p.changed()
	_, err := p.master.adminDo(ctx, p.masterTok, method, p.base+path, in)
	return err
}

// realmSettings are the realm's own settings.
func realmSettings(want OrganizationRealm) map[string]any {
	name := want.DisplayName
	if name == "" {
		name = want.Slug
	}
	return map[string]any{
		"realm":                  want.Slug,
		"enabled":                true,
		"displayName":            name,
		"sslRequired":            "external",
		"registrationAllowed":    false,
		"loginWithEmailAllowed":  true,
		"duplicateEmailsAllowed": false,
		// The password lives nowhere: a person signs in at the Sovereign.
		"resetPasswordAllowed":  false,
		"editUsernameAllowed":   false,
		"bruteForceProtected":   true,
		"accessTokenLifespan":   900,
		"ssoSessionIdleTimeout": 1800,
		"ssoSessionMaxLifespan": 28800,
	}
}

// settings creates the realm when it is absent and corrects its settings. The
// create carries the settings only: a representation that brings its own flows
// or scopes makes Keycloak leave out the ones it gives every realm.
func (p *realmPass) settings(ctx context.Context) error {
	want := realmSettings(p.want)
	var observed map[string]any
	err := p.get(ctx, "", &observed)
	switch {
	case hasStatus(err, http.StatusForbidden):
		return fmt.Errorf("%w (%w)", errRealmNotOurs, err)
	case hasStatus(err, http.StatusNotFound):
		p.changed()
		if _, err := p.master.adminDo(ctx, p.masterTok, http.MethodPost, "", want); err != nil {
			return err
		}
		// The right on the new realm came with its creation: only a token
		// minted after it carries it.
		p.masterTok, err = p.master.serviceAccountToken(ctx)
		return err
	case err != nil:
		return err
	}
	if !differs(want, observed) {
		return nil
	}
	// Keycloak shows a short form of a realm also to an administrator without
	// a role in it, so a realm that is not ours may refuse only here.
	err = p.write(ctx, http.MethodPut, "", want)
	if hasStatus(err, http.StatusForbidden) {
		return fmt.Errorf("%w (%w)", errRealmNotOurs, err)
	}
	return err
}

// userProfile lets a person in who gave no first or last name: the account is
// made from the roster, which holds an address and a role. The address is what
// ties the account to the roster, so only an administrator changes it.
func (p *realmPass) userProfile(ctx context.Context) error {
	var profile map[string]any
	if err := p.get(ctx, "/users/profile", &profile); err != nil {
		return err
	}
	attributes, _ := profile["attributes"].([]any)
	differ := false
	for _, a := range attributes {
		attribute, _ := a.(map[string]any)
		switch attribute["name"] {
		case "firstName", "lastName":
			if _, required := attribute["required"]; required {
				delete(attribute, "required")
				differ = true
			}
		case "email":
			permissions, _ := attribute["permissions"].(map[string]any)
			if edit, _ := permissions["edit"].([]any); len(edit) == 1 && edit[0] == "admin" {
				continue
			}
			attribute["permissions"] = map[string]any{"view": []any{"admin", "user"}, "edit": []any{"admin"}}
			differ = true
		}
	}
	if !differ {
		return nil
	}
	return p.write(ctx, http.MethodPut, "/users/profile", profile)
}

func (p *realmPass) groups(ctx context.Context) error {
	list := func() error {
		var observed []kcGroup
		if err := p.get(ctx, "/groups?max=1000", &observed); err != nil {
			return err
		}
		for _, g := range observed {
			p.groupIDs[g.Name] = g.ID
		}
		return nil
	}
	if err := list(); err != nil {
		return err
	}
	missing := false
	for _, name := range realmGroups {
		if p.groupIDs[name] != "" {
			continue
		}
		missing = true
		if err := p.write(ctx, http.MethodPost, "/groups", kcGroup{Name: name}); err != nil {
			return err
		}
	}
	if !missing {
		return nil
	}
	if err := list(); err != nil {
		return err
	}
	for _, name := range realmGroups {
		if p.groupIDs[name] == "" {
			return fmt.Errorf("group %s is not found after it was created", name)
		}
	}
	return nil
}

// realmScope is a client scope with its one mapper of the same name.
type realmScope struct {
	name        string
	description string
	attributes  map[string]any
	mapper      string
	config      map[string]any
}

func realmScopes(slug string) []realmScope {
	return []realmScope{
		{
			name:        "groups",
			description: "The groups of the signed-in person",
			attributes:  map[string]any{"include.in.token.scope": "true", "display.on.consent.screen": "true"},
			mapper:      "oidc-group-membership-mapper",
			config: map[string]any{
				"full.path": "false", "claim.name": "groups",
				"id.token.claim": "true", "access.token.claim": "true", "userinfo.token.claim": "true",
			},
		},
		{
			name:        "org",
			description: "The Organization the person signed in to",
			attributes:  map[string]any{"include.in.token.scope": "true", "display.on.consent.screen": "false"},
			mapper:      "oidc-hardcoded-claim-mapper",
			config: map[string]any{
				"claim.name": "org_slug", "claim.value": slug, "jsonType.label": "String",
				"id.token.claim": "true", "access.token.claim": "true", "userinfo.token.claim": "true",
			},
		},
	}
}

func (p *realmPass) clientScopes(ctx context.Context) error {
	var observed []map[string]any
	if err := p.get(ctx, "/client-scopes", &observed); err != nil {
		return err
	}
	for _, s := range realmScopes(p.want.Slug) {
		scope := map[string]any{
			"name": s.name, "description": s.description, "protocol": "openid-connect", "attributes": s.attributes,
		}
		mapper := map[string]any{
			"name": s.name, "protocol": "openid-connect", "protocolMapper": s.mapper, "config": s.config,
		}
		have := byName(observed, s.name)
		if have == nil {
			scope["protocolMappers"] = []any{mapper}
			if err := p.write(ctx, http.MethodPost, "/client-scopes", scope); err != nil {
				return err
			}
			continue
		}
		path := "/client-scopes/" + url.PathEscape(text(have["id"]))
		if differs(scope, have) {
			if err := p.write(ctx, http.MethodPut, path, overlay(have, scope)); err != nil {
				return err
			}
		}
		var mappers []map[string]any
		if err := p.get(ctx, path+"/protocol-mappers/models", &mappers); err != nil {
			return err
		}
		haveMapper := byName(mappers, s.name)
		switch {
		case haveMapper == nil:
			if err := p.write(ctx, http.MethodPost, path+"/protocol-mappers/models", mapper); err != nil {
				return err
			}
		case differs(mapper, haveMapper):
			id := text(haveMapper["id"])
			if err := p.write(ctx, http.MethodPut, path+"/protocol-mappers/models/"+url.PathEscape(id), overlay(haveMapper, mapper)); err != nil {
				return err
			}
		}
	}
	return nil
}

// signInFlowSteps sends a person without a session straight on to the
// Sovereign's sign-in: the realm keeps no password a form could ask for.
var signInFlowSteps = KCFlow{
	Alias:       "organization sign-in",
	Description: "An open session, or the Sovereign's sign-in",
	Steps: []KCFlowStep{
		{Authenticator: "auth-cookie", Requirement: "ALTERNATIVE"},
		{Authenticator: "identity-provider-redirector", Requirement: "ALTERNATIVE", Config: map[string]string{"defaultProvider": brokerAlias}},
	},
}

// firstSignInFlowSteps links a person the Sovereign vouches for to the account
// the roster made, and creates none: without an account there is no way in.
var firstSignInFlowSteps = KCFlow{
	Alias:       "organization first sign-in",
	Description: "Only a person who already has an account here",
	Steps: []KCFlowStep{
		{Authenticator: "idp-detect-existing-broker-user", Requirement: "REQUIRED"},
		{Authenticator: "idp-auto-link", Requirement: "REQUIRED"},
	},
}

func (p *realmPass) signInFlow(ctx context.Context) error {
	if p.want.OwnSignInFlow {
		return nil
	}
	changed, err := p.master.syncBrowserFlow(ctx, p.masterTok, p.base, signInFlowSteps)
	if changed {
		p.changed()
	}
	return err
}

const providerPath = "/identity-provider/instances"

// firstSignInFlow keeps the flow the identity provider names. A provider that
// stands is moved to the replacement here, before the old flow is deleted; one
// that does not is created with it by the next piece.
func (p *realmPass) firstSignInFlow(ctx context.Context) error {
	var provider map[string]any
	err := p.get(ctx, providerPath+"/"+brokerAlias, &provider)
	if err != nil && !hasStatus(err, http.StatusNotFound) {
		return err
	}
	alias, changed, err := p.master.syncBoundFlow(ctx, p.masterTok, p.base, firstSignInFlowSteps, text(provider["firstBrokerLoginFlowAlias"]),
		func(alias string) error {
			if provider == nil {
				return nil
			}
			moved := overlay(provider, map[string]any{"firstBrokerLoginFlowAlias": alias})
			_, err := p.master.adminDo(ctx, p.masterTok, http.MethodPut, p.base+providerPath+"/"+brokerAlias, moved)
			return err
		})
	if changed {
		p.changed()
	}
	p.firstLoginFlow = alias
	return err
}

// brokerEndpoint is where the Sovereign's realm sends a person back to.
func (l *LiveOrganizationRealms) brokerEndpoint(slug string) string {
	return l.publicURL + "/realms/" + url.PathEscape(slug) + "/broker/" + brokerAlias + "/endpoint"
}

// brokerClient keeps the client the realm signs in with, in the Sovereign's
// realm.
func (p *realmPass) brokerClient(ctx context.Context) error {
	base, tok := url.PathEscape(p.sovereign.realm), p.sovereignTok
	id := brokerClientID(p.want.Slug)
	want := map[string]any{
		"clientId":                  id,
		"name":                      "Sign-in of Organization " + p.want.Slug,
		"enabled":                   true,
		"protocol":                  "openid-connect",
		"publicClient":              false,
		"clientAuthenticatorType":   "client-secret",
		"standardFlowEnabled":       true,
		"implicitFlowEnabled":       false,
		"directAccessGrantsEnabled": false,
		"serviceAccountsEnabled":    false,
		"fullScopeAllowed":          false,
		"redirectUris":              []any{p.brokerEndpoint(p.want.Slug)},
		"attributes": map[string]any{
			"post.logout.redirect.uris": p.brokerEndpoint(p.want.Slug) + "/logout_response",
			organizationAttribute:       p.want.Slug,
		},
	}
	client, changed, err := p.sovereign.ensureClient(ctx, tok, base, want, func(have map[string]any) error {
		return ownBrokerClient(have, p.want.Slug)
	})
	if changed {
		p.changed()
	}
	if err != nil {
		return err
	}
	p.broker, err = p.sovereign.secretOf(ctx, tok, base, text(client["id"]))
	return err
}

// ownBrokerClient refuses a client this controller did not make for slug.
func ownBrokerClient(have map[string]any, slug string) error {
	attributes, _ := have["attributes"].(map[string]any)
	if text(attributes[organizationAttribute]) == slug {
		return nil
	}
	return fmt.Errorf("the Sovereign's realm holds a client %s that is not this Organization's: it is left as it is", brokerClientID(slug))
}

func (p *realmPass) identityProvider(ctx context.Context) error {
	issuer := p.publicURL + "/realms/" + url.PathEscape(p.sovereign.realm)
	oidc := issuer + "/protocol/openid-connect"
	config := map[string]any{
		"clientId":          brokerClientID(p.want.Slug),
		"clientAuthMethod":  "client_secret_post",
		"issuer":            issuer,
		"authorizationUrl":  oidc + "/auth",
		"tokenUrl":          oidc + "/token",
		"userInfoUrl":       oidc + "/userinfo",
		"jwksUrl":           oidc + "/certs",
		"logoutUrl":         oidc + "/logout",
		"defaultScope":      "openid profile email",
		"syncMode":          "FORCE",
		"validateSignature": "true",
		"useJwksUrl":        "true",
		"guiOrder":          "1",
		brokerMarkerKey:     p.broker.mark(),
	}
	want := map[string]any{
		"alias":       brokerAlias,
		"displayName": "Sovereign SSO",
		"providerId":  "keycloak-oidc",
		"enabled":     true,
		// The Sovereign's realm holds one account per address, only an
		// administrator changes that address, and the roster's people have a
		// verified account there before this realm knows them
		// (EnsureGroupMembers), so an address it vouches for is that person's.
		"trustEmail":                true,
		"storeToken":                false,
		"addReadTokenRoleOnCreate":  false,
		"linkOnly":                  false,
		"firstBrokerLoginFlowAlias": p.firstLoginFlow,
		"config":                    config,
	}
	var have map[string]any
	err := p.get(ctx, providerPath+"/"+brokerAlias, &have)
	absent := hasStatus(err, http.StatusNotFound)
	if err != nil && !absent {
		return err
	}
	if !absent && !differs(want, have) {
		return nil
	}
	config["clientSecret"] = p.broker.secret
	if absent {
		return p.write(ctx, http.MethodPost, providerPath, want)
	}
	return p.write(ctx, http.MethodPut, providerPath+"/"+brokerAlias, overlay(have, want))
}

// members makes the accounts of the realm exactly the roster, each in the one
// group of its role. It looks at every account, not at the groups' members: a
// pass cut between two writes leaves an account in no group, and an account in
// no group still signs in.
//
// An account that is not on the roster, or whose address is not verified, is
// removed: this realm keeps nothing of its own in an account, and a person on
// the roster gets a new one at once, linked again at the next sign-in.
func (p *realmPass) members(ctx context.Context) error {
	want := make(map[string]string, len(p.want.Members))
	for _, m := range p.want.Members {
		want[strings.ToLower(strings.TrimSpace(m.Email))] = m.Group
	}
	accounts, err := p.master.accounts(ctx, p.masterTok, p.base+"/users")
	if err != nil {
		return err
	}
	in := map[string]map[string]bool{} // group -> the ids of its accounts
	for _, group := range realmGroups {
		users, err := p.master.groupMembers(ctx, p.masterTok, p.base, p.groupIDs[group])
		if err != nil {
			return err
		}
		in[group] = make(map[string]bool, len(users))
		for _, u := range users {
			in[group][u.ID] = true
		}
	}
	placed := map[string]bool{}
	for _, u := range accounts {
		group, known := want[u.address()]
		if !known || !u.EmailVerified {
			if err := p.write(ctx, http.MethodDelete, "/users/"+url.PathEscape(u.ID), nil); err != nil {
				return err
			}
			continue
		}
		placed[u.address()] = true
		// The new group comes before the old one goes: whoever is cut off
		// between the two has a group too many, never none.
		if !in[group][u.ID] {
			if err := p.write(ctx, http.MethodPut, p.membership(u.ID, group), nil); err != nil {
				return err
			}
		}
		for _, other := range realmGroups {
			if other == group || !in[other][u.ID] {
				continue
			}
			if err := p.write(ctx, http.MethodDelete, p.membership(u.ID, other), nil); err != nil {
				return err
			}
		}
	}
	for _, m := range p.want.Members {
		email := strings.ToLower(strings.TrimSpace(m.Email))
		if placed[email] {
			continue
		}
		p.changed()
		id, err := p.master.ensureUser(ctx, p.masterTok, p.base, email, m.Group)
		if err != nil {
			return err
		}
		if err := p.write(ctx, http.MethodPut, p.membership(id, m.Group), nil); err != nil {
			return err
		}
	}
	return nil
}

// membership is the path of one account's place in one of the realm's groups.
func (p *realmPass) membership(userID, group string) string {
	return "/users/" + url.PathEscape(userID) + "/groups/" + url.PathEscape(p.groupIDs[group])
}

// registrarClient keeps the client the SSO bridge registers applications with:
// its roles, and the stored copy of its secret.
func (p *realmPass) registrarClient(ctx context.Context) error {
	want := map[string]any{
		"clientId":                  registrarClientID,
		"name":                      "Registers the applications of this Organization",
		"enabled":                   true,
		"protocol":                  "openid-connect",
		"publicClient":              false,
		"clientAuthenticatorType":   "client-secret",
		"standardFlowEnabled":       false,
		"implicitFlowEnabled":       false,
		"directAccessGrantsEnabled": false,
		"serviceAccountsEnabled":    true,
		"fullScopeAllowed":          true,
	}
	client, changed, err := p.master.ensureClient(ctx, p.masterTok, p.base, want, nil)
	if changed {
		p.changed()
	}
	if err != nil {
		return err
	}
	id := text(client["id"])
	if err := p.registrarRoles(ctx, id); err != nil {
		return err
	}
	held, err := p.master.secretOf(ctx, p.masterTok, p.base, id)
	if err != nil {
		return err
	}
	stored, err := p.secrets.Version(ctx, p.want.Slug)
	if err != nil {
		return err
	}
	attributes, _ := client["attributes"].(map[string]any)
	if stored != "" && text(attributes[registrarVersionAttribute]) == stored+":"+fingerprint(held.secret) {
		return nil
	}
	p.changed()
	if stored, err = p.secrets.Put(ctx, p.want.Slug, registrarClientID, held.secret); err != nil {
		return err
	}
	return p.write(ctx, http.MethodPut, "/clients/"+url.PathEscape(id), overlay(client, map[string]any{
		"attributes": map[string]any{registrarVersionAttribute: stored + ":" + fingerprint(held.secret)},
	}))
}

// registrarRoles gives the registrar's service account exactly registrarRoles.
func (p *realmPass) registrarRoles(ctx context.Context, clientUUID string) error {
	var account kcUser
	if err := p.get(ctx, "/clients/"+url.PathEscape(clientUUID)+"/service-account-user", &account); err != nil {
		return err
	}
	management, err := p.master.realmClient(ctx, p.masterTok, p.base, "realm-management")
	if err != nil {
		return err
	}
	if management == nil {
		return errors.New("the realm has no client realm-management")
	}
	managementID := url.PathEscape(text(management["id"]))
	mappings := "/users/" + url.PathEscape(account.ID) + "/role-mappings/clients/" + managementID
	var held []map[string]any
	if err := p.get(ctx, mappings, &held); err != nil {
		return err
	}
	var excess, missing []map[string]any
	for _, role := range held {
		if !slices.Contains(registrarRoles, text(role["name"])) {
			excess = append(excess, role)
		}
	}
	for _, name := range registrarRoles {
		if byName(held, name) != nil {
			continue
		}
		var role map[string]any
		if err := p.get(ctx, "/clients/"+managementID+"/roles/"+url.PathEscape(name), &role); err != nil {
			return err
		}
		missing = append(missing, role)
	}
	if len(excess) > 0 {
		if err := p.write(ctx, http.MethodDelete, mappings, excess); err != nil {
			return err
		}
	}
	if len(missing) > 0 {
		return p.write(ctx, http.MethodPost, mappings, missing)
	}
	return nil
}

// DeleteRealm removes the realm first: with it go the accounts and every
// application's client. What it leaves on a failure the next call removes.
func (l *LiveOrganizationRealms) DeleteRealm(ctx context.Context, slug string) error {
	if err := l.nameAllowed(slug); err != nil {
		return err
	}
	tok, err := l.master.serviceAccountToken(ctx)
	if err != nil {
		return fmt.Errorf("realm %s: sign-in to realm master: %w", slug, err)
	}
	if _, err := l.master.adminDo(ctx, tok, http.MethodDelete, url.PathEscape(slug), nil); err != nil && !hasStatus(err, http.StatusNotFound) {
		if hasStatus(err, http.StatusForbidden) {
			err = fmt.Errorf("%w (%w)", errRealmNotOurs, err)
		}
		return fmt.Errorf("realm %s: delete: %w", slug, err)
	}

	base := url.PathEscape(l.sovereign.realm)
	if tok, err = l.sovereign.serviceAccountToken(ctx); err != nil {
		return fmt.Errorf("realm %s: sign-in to the Sovereign's realm: %w", slug, err)
	}
	client, err := l.sovereign.realmClient(ctx, tok, base, brokerClientID(slug))
	if err != nil {
		return fmt.Errorf("realm %s: broker client: %w", slug, err)
	}
	if client != nil && ownBrokerClient(client, slug) == nil {
		path := base + "/clients/" + url.PathEscape(text(client["id"]))
		if _, err := l.sovereign.adminDo(ctx, tok, http.MethodDelete, path, nil); err != nil && !hasStatus(err, http.StatusNotFound) {
			return fmt.Errorf("realm %s: broker client: %w", slug, err)
		}
	}
	if err := l.secrets.Delete(ctx, slug); err != nil {
		return fmt.Errorf("realm %s: registrar secret: %w", slug, err)
	}
	return nil
}

// realmClient returns the client with this client id, or nil.
func (k *LiveKeycloak) realmClient(ctx context.Context, tok, base, clientID string) (map[string]any, error) {
	var list []map[string]any
	if err := k.adminGet(ctx, tok, base+"/clients?clientId="+url.QueryEscape(clientID), &list); err != nil {
		return nil, err
	}
	for _, c := range list {
		if text(c["clientId"]) == clientID {
			return c, nil
		}
	}
	return nil, nil
}

// ensureClient creates the client or corrects it and returns what the realm
// then holds. may refuses a client that stands but is not the caller's.
func (k *LiveKeycloak) ensureClient(ctx context.Context, tok, base string, want map[string]any, may func(map[string]any) error) (map[string]any, bool, error) {
	clientID := text(want["clientId"])
	have, err := k.realmClient(ctx, tok, base, clientID)
	if err != nil {
		return nil, false, err
	}
	if have != nil {
		if may != nil {
			if err := may(have); err != nil {
				return nil, false, err
			}
		}
		if !differs(want, have) {
			return have, false, nil
		}
		_, err = k.adminDo(ctx, tok, http.MethodPut, base+"/clients/"+url.PathEscape(text(have["id"])), overlay(have, want))
	} else {
		_, err = k.adminDo(ctx, tok, http.MethodPost, base+"/clients", want)
	}
	if err != nil {
		return nil, true, err
	}
	if have, err = k.realmClient(ctx, tok, base, clientID); err != nil {
		return nil, true, err
	}
	if have == nil {
		return nil, true, fmt.Errorf("client %s is not found after it was written", clientID)
	}
	return have, true, nil
}

// secretOf reads a confidential client's secret and lets Keycloak draw one
// when the client has none.
func (k *LiveKeycloak) secretOf(ctx context.Context, tok, base, id string) (clientSecret, error) {
	path := base + "/clients/" + url.PathEscape(id) + "/client-secret"
	var credential struct {
		Value string `json:"value"`
	}
	if err := k.adminGet(ctx, tok, path, &credential); err != nil {
		return clientSecret{}, err
	}
	if credential.Value == "" {
		body, err := k.adminDo(ctx, tok, http.MethodPost, path, map[string]any{})
		if err != nil {
			return clientSecret{}, err
		}
		if err := json.Unmarshal(body, &credential); err != nil {
			return clientSecret{}, fmt.Errorf("the new secret of a client does not decode: %w", err)
		}
	}
	if credential.Value == "" {
		return clientSecret{}, errors.New("a confidential client has no secret")
	}
	return clientSecret{id: id, secret: credential.Value}, nil
}

// differs reports whether observed lacks something of want. want is compared
// as Keycloak would answer it, through JSON.
func differs(want, observed map[string]any) bool {
	raw, err := json.Marshal(want)
	if err != nil {
		return true
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return true
	}
	return !covers(decoded, observed)
}

// overlay is observed with want laid over it, objects merged key by key: a
// write that keeps what this controller has no opinion on.
func overlay(observed, want map[string]any) map[string]any {
	out := make(map[string]any, len(observed)+len(want))
	for k, v := range observed {
		out[k] = v
	}
	for k, v := range want {
		inner, isObject := v.(map[string]any)
		below, hasObject := out[k].(map[string]any)
		if isObject && hasObject {
			out[k] = overlay(below, inner)
			continue
		}
		out[k] = v
	}
	return out
}

// byName returns the object whose name is name, or nil.
func byName(list []map[string]any, name string) map[string]any {
	for _, o := range list {
		if text(o["name"]) == name {
			return o
		}
	}
	return nil
}

func text(v any) string {
	s, _ := v.(string)
	return s
}
