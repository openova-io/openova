package controller

// The realm of an Organization (ADR-0069).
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
//   - The people of the Organization's roster have an account here. A person
//     the Sovereign knows but the roster does not is refused at the first
//     sign-in; a person who leaves the roster loses the account. The accounts
//     an application makes for its own users are left alone
//     (organization_realm_members.go).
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
	"maps"
	"net/http"
	"net/url"
	"reflect"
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

	// organizationAttribute marks what this controller made, with the
	// Organization it belongs to: the realm, each member's account in it and
	// the broker client in the Sovereign's realm. An account or a client
	// without the mark is somebody else's: it is neither taken over nor deleted.
	organizationAttribute = "openova.organization"

	// registrarVersionAttribute holds, on the registrar client, the version of
	// the stored copy of its secret and a fingerprint of the secret. Each
	// region's store counts for itself: its id follows the name, after a dot.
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

// errReservedRealm refuses the names of the platform's own realms.
var errReservedRealm = errors.New("this name belongs to a realm of the platform itself, so the Organization gets no sign-in realm: " +
	"delete it and create it again under another name")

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
	// Held keeps the account the person has and makes none where there is none:
	// the Sovereign's realm has not answered for this person (rosterAfter).
	Held bool
	// Unproven takes the account away and makes none: the Sovereign's realm has
	// not proven that the address is this person's (rosterAfter).
	Unproven bool
}

// OrganizationRealms keeps the realms of the Organizations.
type OrganizationRealms interface {
	// EnsureRealm brings the realm to its wanted state and returns its name
	// only when the whole of it was read back. With the name it may return a
	// *RealmOpenError: the realm stands, and something in it waits.
	EnsureRealm(ctx context.Context, want OrganizationRealm) (realmName string, err error)

	// DeleteRealm removes the realm with every account in it, the client it
	// signed in with and the stored secret. What is already gone is a success.
	DeleteRealm(ctx context.Context, slug string) error

	// ApplyRealmProfile gives the realm the client profiles, the client
	// policies and the browser flow of a realm profile.
	ApplyRealmProfile(ctx context.Context, realm string, p RealmProfile) error
}

// RegistrarSecrets stores the secret of each realm's registrar client where
// the SSO bridge of a region reads it. The controller can write and delete,
// never read.
type RegistrarSecrets interface {
	// Version is the live version of the stored secret, "" when there is none.
	Version(ctx context.Context, region, slug string) (string, error)
	// Put stores the client and its secret and returns the new version.
	Put(ctx context.Context, region, slug, clientID, secret string) (version string, err error)
	// Delete removes every version. An absent one is a success.
	Delete(ctx context.Context, region, slug string) error
}

// RealmOpenError says what is open although the realm stands and people sign in
// with it: the other regions the registrar's secret could not be brought to (a
// bridge of such a region registers no application until it is there), and the
// accounts that wait for a person (switchedOff).
type RealmOpenError struct{ err error }

func (e *RealmOpenError) Error() string { return e.err.Error() }

func (e *RealmOpenError) Unwrap() error { return e.err }

// uncountedError is the failure of a pass that could not count the accounts that
// wait for a person: what an earlier pass said of them holds still.
type uncountedError struct{ error }

func (e uncountedError) Unwrap() error { return e.error }

// LiveOrganizationRealms keeps the realms on the Sovereign's Keycloak.
type LiveOrganizationRealms struct {
	// master signs in to realm master as the client that may create realms.
	master *LiveKeycloak
	// sovereign signs in to the Sovereign's realm.
	sovereign *LiveKeycloak
	secrets   RegistrarSecrets
	// regions hold a store each: the controller's own first, then its peers.
	regions []string
	// publicURL is the address a browser reaches Keycloak at.
	publicURL string
}

// NewLiveOrganizationRealms constructs a LiveOrganizationRealms. The secret of
// the master client is read from secretFile at each sign-in, so a rotated one
// is taken up without a restart. ownRegion is the id of the region the
// controller runs in and regions are those of the Sovereign; a region without
// an id has no peers, since none could know its identity.
func NewLiveOrganizationRealms(sovereign *LiveKeycloak, clientID, secretFile, publicURL string, secrets RegistrarSecrets, ownRegion string, regions []string) *LiveOrganizationRealms {
	master := NewLiveKeycloak(sovereign.addr, "master", clientID, "")
	master.secretFile = secretFile
	stores := []string{ownRegion}
	if ownRegion != "" {
		stores = append(stores, slices.DeleteFunc(slices.Clone(regions), func(r string) bool { return r == ownRegion })...)
	}
	return &LiveOrganizationRealms{
		master:    master,
		sovereign: sovereign,
		secrets:   secrets,
		regions:   stores,
		publicURL: strings.TrimRight(publicURL, "/"),
	}
}

// realmMembers reads the roster into the realm's members: one entry per
// person, in the group of the strongest role the roster gives.
func realmMembers(org *orgapi.Organization) []RealmMember {
	var out []RealmMember
	at := map[string]int{}
	for _, o := range org.Spec.People() {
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
		return fmt.Errorf("realm %q: %w", slug, errReservedRealm)
	}
	return nil
}

func brokerClientID(slug string) string { return slug + "-broker" }

// EnsureRealm runs passes over the realm until one finds nothing to write. A
// peer region whose store does not answer and an account that waits for a person
// take no sign-in away: they are named beside the realm.
func (l *LiveOrganizationRealms) EnsureRealm(ctx context.Context, want OrganizationRealm) (string, error) {
	if err := l.nameAllowed(want.Slug); err != nil {
		return "", err
	}
	var open *RealmOpenError
	wrote, err := l.pass(ctx, want)
	if err != nil && !errors.As(err, &open) {
		return "", fmt.Errorf("realm %s: %w", want.Slug, err)
	}
	if len(wrote) == 0 {
		return want.Slug, err
	}
	if wrote, err = l.pass(ctx, want); err != nil && !errors.As(err, &open) {
		return "", fmt.Errorf("realm %s: %w", want.Slug, err)
	}
	if len(wrote) > 0 {
		return "", errors.Join(fmt.Errorf("realm %s: still differs after it was written: %s", want.Slug, strings.Join(wrote, ", ")), err)
	}
	return want.Slug, err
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

	// realmAttributes are the realm's as they were read, marked whether the
	// mark of this Organization is among them.
	realmAttributes map[string]any
	marked          bool
	renames         bool // the realm lets an administrator change a user name

	piece   string
	wrote   []string
	refused []error // what was refused to single accounts
	peers   []error // the peer regions without the registrar's secret
	waiting []error // the accounts that wait for a person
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

// pass looks at each piece once and returns the pieces it wrote. A
// *RealmOpenError comes with them when nothing else is wrong.
func (l *LiveOrganizationRealms) pass(ctx context.Context, want OrganizationRealm) ([]string, error) {
	p := &realmPass{LiveOrganizationRealms: l, want: want, base: url.PathEscape(want.Slug), groupIDs: map[string]string{}}
	steps := []struct {
		piece string
		run   func(context.Context) error
	}{
		{"settings", p.settings},
		{"user profile", p.userProfile},
		{"user names", p.userNames},
		{"groups", p.groups},
		// As early as it can: whoever left the roster loses the account also
		// when a later piece fails.
		{"members", p.members},
		{"client scopes", p.clientScopes},
		{"sign-in flow", p.signInFlow},
		{"first sign-in flow", p.firstSignInFlow},
		{"broker client", p.brokerClient},
		{"identity provider", p.identityProvider},
		{"registrar client", p.registrarClient},
		{"switched-off accounts", p.switchedOff},
	}
	var err error
	if p.sovereignTok, err = l.sovereign.serviceAccountToken(ctx); err != nil {
		return nil, uncountedError{fmt.Errorf("sign-in to the Sovereign's realm: %w", err)}
	}
	if p.masterTok, err = l.master.serviceAccountToken(ctx); err != nil {
		return nil, uncountedError{fmt.Errorf("sign-in to realm master: %w", err)}
	}
	for _, s := range steps {
		p.piece = s.piece
		if err := s.run(ctx); err != nil {
			return nil, p.failed(ctx, err)
		}
	}
	if len(p.refused) > 0 {
		return nil, p.refusals(p.waiting)
	}
	open := p.waiting
	if err := errors.Join(p.peers...); err != nil {
		open = append(open, fmt.Errorf("the applications' registrar is not in every region: %w", err))
	}
	if len(open) > 0 {
		return p.wrote, &RealmOpenError{errors.Join(open...)}
	}
	return p.wrote, nil
}

// failed is what a pass says that a piece ended: the failure first, then who was
// refused, then the accounts that wait for a person. They wait for that person
// whatever else fails, so they are counted here too.
func (p *realmPass) failed(ctx context.Context, err error) error {
	err = fmt.Errorf("%s: %w", p.piece, err)
	// Without its settings nothing is known of the realm.
	counted := p.piece != "settings" && p.switchedOff(ctx) == nil
	if !counted {
		p.waiting = nil
	}
	if len(p.refused) > 0 {
		err = errors.Join(err, p.refusals(p.waiting))
	} else {
		err = errors.Join(append([]error{err}, p.waiting...)...)
	}
	if !counted {
		return uncountedError{err}
	}
	return err
}

func (p *realmPass) refusals(waiting []error) error {
	return fmt.Errorf("members: %w", errors.Join(slices.Concat(p.refused, waiting)...))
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
		marked := overlay(want, map[string]any{"attributes": map[string]any{organizationAttribute: p.want.Slug}})
		if _, err := p.master.adminDo(ctx, p.masterTok, http.MethodPost, "", marked); err != nil {
			return err
		}
		p.marked = true
		// The right on the new realm came with its creation: only a token
		// minted after it carries it.
		p.masterTok, err = p.master.serviceAccountToken(ctx)
		return err
	case err != nil:
		return err
	}
	p.realmAttributes, _ = observed["attributes"].(map[string]any)
	p.renames, _ = observed["editUsernameAllowed"].(bool)
	switch text(p.realmAttributes[organizationAttribute]) {
	case p.want.Slug:
		p.marked = true
	case "": // not made by this controller, or the mark was lost: members decides
	default:
		return errRealmNotOurs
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
// ties the account to the roster, so only an administrator changes it. The mark
// of a member's account and the one of an account switched off here are an
// administrator's alone, to read and to write: a person can neither put them on
// their account nor take them off.
func (p *realmPass) userProfile(ctx context.Context) error {
	var profile map[string]any
	if err := p.get(ctx, "/users/profile", &profile); err != nil {
		return err
	}
	attributes, _ := profile["attributes"].([]any)
	admin := []any{"admin"}
	marks := map[string]string{
		organizationAttribute: "Member of the Organization",
		switchedOffAttribute:  "Switched off: it held an owner's address",
		setAsideAttribute:     "Switched off: its person has a new address",
		offBeforeAttribute:    "Was switched off already, and stays so",
	}
	differ := false
	for _, a := range attributes {
		attribute, _ := a.(map[string]any)
		switch attribute["name"] {
		case organizationAttribute, switchedOffAttribute, setAsideAttribute, offBeforeAttribute:
			delete(marks, text(attribute["name"]))
			only := map[string]any{"view": admin, "edit": admin}
			if !reflect.DeepEqual(attribute["permissions"], only) {
				attribute["permissions"] = only
				differ = true
			}
		case "firstName", "lastName":
			if _, required := attribute["required"]; required {
				delete(attribute, "required")
				differ = true
			}
		case "email", "username":
			permissions, _ := attribute["permissions"].(map[string]any)
			if edit, _ := permissions["edit"].([]any); len(edit) == 1 && edit[0] == "admin" {
				continue
			}
			attribute["permissions"] = map[string]any{"view": []any{"admin", "user"}, "edit": []any{"admin"}}
			differ = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(marks)) {
		attributes = append(attributes, map[string]any{
			"name":        name,
			"displayName": marks[name],
			"permissions": map[string]any{"view": admin, "edit": admin},
			"multivalued": false,
		})
		profile["attributes"], differ = attributes, true
	}
	if !differ {
		return nil
	}
	return p.write(ctx, http.MethodPut, "/users/profile", profile)
}

// userNames lets an administrator change a user name: an account goes with its
// person to another address (follow). It comes after userProfile, which keeps the
// person from doing it.
func (p *realmPass) userNames(ctx context.Context) error {
	if p.renames {
		return nil
	}
	return p.write(ctx, http.MethodPut, "", map[string]any{"editUsernameAllowed": true})
}

// noDefaultGroup takes the member groups out of those every new account gets: a
// customer an application adds is no member. A realm without the mark keeps
// them, it is not judged yet.
func (p *realmPass) noDefaultGroup(ctx context.Context) error {
	if !p.marked {
		return nil
	}
	var given []kcGroup
	if err := p.get(ctx, "/default-groups", &given); err != nil {
		return err
	}
	for _, g := range given {
		if !slices.Contains(realmGroups, g.Name) || g.ID != p.groupIDs[g.Name] {
			continue
		}
		if err := p.write(ctx, http.MethodDelete, "/default-groups/"+url.PathEscape(g.ID), nil); err != nil {
			return err
		}
	}
	return nil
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
	if err := p.noDefaultGroup(ctx); err != nil {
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
	// Who signs out at the Sovereign, or is signed out there, is signed out in
	// this realm and in its applications. Keycloak makes this call to itself, so
	// it takes the address inside the cluster. The call names the person and not
	// one session of theirs: when a person's sessions are all ended at once,
	// Keycloak (26.3.3) calls for the first alone. A browser that is still signed
	// in at the Sovereign comes back without a question.
	signOut := p.sovereign.addr + "/realms/" + url.PathEscape(p.want.Slug) + "/protocol/openid-connect/logout/backchannel-logout"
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
			"post.logout.redirect.uris":           p.brokerEndpoint(p.want.Slug) + "/logout_response",
			"backchannel.logout.url":              signOut,
			"backchannel.logout.session.required": "false",
			organizationAttribute:                 p.want.Slug,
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

// identityProvider keeps the Sovereign's realm as the realm's identity provider
// and the mapper that names a person who comes from there.
func (p *realmPass) identityProvider(ctx context.Context) error {
	if err := p.sovereignBroker(ctx); err != nil {
		return err
	}
	return p.brokerUserName(ctx)
}

// brokerUserName keeps the mapper that decides which user name a person brings.
// The first sign-in looks for an account by the address and then by the user
// name, and the user name must never find one: that of the Sovereign's realm can
// come from a company's directory, and an application's customer can have chosen
// a member's address as theirs. So it is the id of the person's account at the
// Sovereign, which Keycloak made and nobody chose. The account keeps its own
// name: IMPORT writes nothing to an account that stands.
func (p *realmPass) brokerUserName(ctx context.Context) error {
	const name = "user name finds no account"
	want := map[string]any{
		"name":                   name,
		"identityProviderAlias":  brokerAlias,
		"identityProviderMapper": "oidc-username-idp-mapper",
		"config":                 map[string]any{"template": "${CLAIM.sub}", "target": "LOCAL", "syncMode": "IMPORT"},
	}
	path := providerPath + "/" + brokerAlias + "/mappers"
	var mappers []map[string]any
	if err := p.get(ctx, path, &mappers); err != nil {
		return err
	}
	have := byName(mappers, name)
	switch {
	case have == nil:
		return p.write(ctx, http.MethodPost, path, want)
	case differs(want, have):
		return p.write(ctx, http.MethodPut, path+"/"+url.PathEscape(text(have["id"])), overlay(have, want))
	}
	return nil
}

func (p *realmPass) sovereignBroker(ctx context.Context) error {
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
		// At every sign-in, not only the first: a person whose address the
		// Sovereign's realm has not seen proven gets no further than this.
		"filteredByClaim":  "true",
		"claimFilterName":  "email_verified",
		"claimFilterValue": "true",
		brokerMarkerKey:    p.broker.mark(),
	}
	want := map[string]any{
		"alias":       brokerAlias,
		"displayName": "Sovereign SSO",
		"providerId":  "keycloak-oidc",
		"enabled":     true,
		// The Sovereign's realm holds one account per address and only an
		// administrator changes that address. It also holds accounts whose
		// address nobody proved, such as those a company's own sign-in service
		// made: trustEmail does not look at that, the claim filter above does.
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

// registrarClient keeps the client the SSO bridge registers applications with:
// its roles, and the copy of its secret in the store of every region. A fault
// of a peer region's store is noted and holds nothing else.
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
	attributes, _ := client["attributes"].(map[string]any)
	marks, err := p.storeRegistrarEverywhere(ctx, held.secret, attributes)
	if err != nil || len(marks) == 0 {
		return err
	}
	return p.write(ctx, http.MethodPut, "/clients/"+url.PathEscape(id), overlay(client, map[string]any{"attributes": marks}))
}

// registrarMarkName is the attribute with the mark of region's stored copy.
func registrarMarkName(region string) string {
	if region == "" {
		return registrarVersionAttribute
	}
	return registrarVersionAttribute + "." + region
}

// storeRegistrarEverywhere brings the secret into the store of every region and
// returns the marks that attributes does not hold yet.
func (p *realmPass) storeRegistrarEverywhere(ctx context.Context, secret string, attributes map[string]any) (map[string]any, error) {
	marks := map[string]any{}
	for i, region := range p.regions {
		name := registrarMarkName(region)
		mark, err := p.storeRegistrar(ctx, region, secret, text(attributes[name]))
		switch {
		case err != nil && i == 0:
			return nil, err
		case err != nil:
			p.peers = append(p.peers, fmt.Errorf("region %s: %w", region, err))
		case mark != text(attributes[name]):
			marks[name] = mark
		}
	}
	return marks, nil
}

// storeRegistrar stores the secret in region unless the copy there is the one
// mark names, and returns the mark of the copy that lies there.
func (p *realmPass) storeRegistrar(ctx context.Context, region, secret, mark string) (string, error) {
	stored, err := p.secrets.Version(ctx, region, p.want.Slug)
	if err != nil {
		return "", err
	}
	if stored != "" && mark == stored+":"+fingerprint(secret) {
		return mark, nil
	}
	if stored, err = p.secrets.Put(ctx, region, p.want.Slug, registrarClientID, secret); err != nil {
		return "", err
	}
	return stored + ":" + fingerprint(secret), nil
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
// application's client. What it leaves on a failure the next call removes. A
// realm of the platform itself was never made here: nothing of it is touched,
// and an Organization that carries such a name can go.
func (l *LiveOrganizationRealms) DeleteRealm(ctx context.Context, slug string) error {
	if errors.Is(l.nameAllowed(slug), errReservedRealm) {
		return nil
	}
	tok, err := l.master.serviceAccountToken(ctx)
	if err != nil {
		return fmt.Errorf("realm %s: sign-in to realm master: %w", slug, err)
	}
	var realm struct {
		Attributes map[string]string `json:"attributes"`
	}
	if err := l.master.adminGet(ctx, tok, url.PathEscape(slug), &realm); err != nil && !hasStatus(err, http.StatusNotFound) {
		if hasStatus(err, http.StatusForbidden) {
			err = fmt.Errorf("%w (%w)", errRealmNotOurs, err)
		}
		return fmt.Errorf("realm %s: %w", slug, err)
	}
	if mark := realm.Attributes[organizationAttribute]; mark != "" && mark != slug {
		return fmt.Errorf("realm %s: %w", slug, errRealmNotOurs)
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
	var kept []error
	for _, region := range l.regions {
		if err := l.secrets.Delete(ctx, region, slug); err != nil {
			kept = append(kept, fmt.Errorf("realm %s: registrar secret in region %q: %w", slug, region, err))
		}
	}
	return errors.Join(kept...)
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
