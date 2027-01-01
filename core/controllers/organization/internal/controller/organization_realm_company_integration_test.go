package controller

import (
	"bufio"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// itCompany is the alias of a company's own sign-in service in the Sovereign's
// realm.
const itCompany = "company"

func (e *orgRealmIT) personOf(username, email string, verified bool) map[string]any {
	return map[string]any{
		"username": username, "email": email, "emailVerified": verified, "enabled": true, "firstName": "Example", "lastName": "Person",
		"credentials": []any{map[string]any{"type": "password", "value": itPassword, "temporary": false}},
	}
}

// company puts a company's own sign-in service in front of the Sovereign's
// realm, with the configuration this controller writes for one and the given
// first sign-in. It answers the realm that stands in for the service.
func (e *orgRealmIT) company(t *testing.T, flow string) string {
	t.Helper()
	const secret = "company-test"
	company := e.sovereign + "-company"
	itRealm(e.ctx, t, e.admin, company)
	e.in(company).raw(http.MethodPost, "clients", map[string]any{
		"clientId": "sovereign", "secret": secret, "publicClient": false, "redirectUris": []string{"*"},
	})
	issuer := e.addr + "/realms/" + url.PathEscape(company)
	at := issuer + "/protocol/openid-connect"
	e.in(e.sovereign).raw(http.MethodPost, "identity-provider/instances", KCIdentityProvider{
		Alias: itCompany, ProviderID: "oidc", Enabled: true, FirstBrokerLoginFlowAlias: flow,
		Config: buildIdPConfig(orgapi.OrganizationFederationConf{
			ClientID: "sovereign", Issuer: issuer, AuthorizationURL: at + "/auth", TokenURL: at + "/token", JwksURL: at + "/certs",
		}, secret),
	})
	return company
}

// signInThrough sends every person who signs in at the Sovereign's realm on to
// the identity provider with this alias; realm holds its sign-in form.
func (e *orgRealmIT) signInThrough(t *testing.T, alias, realm string) {
	t.Helper()
	s := e.in(e.sovereign)
	var steps []map[string]any
	s.get("authentication/flows/browser/executions", &steps)
	for _, step := range steps {
		if text(step["providerId"]) != "identity-provider-redirector" {
			continue
		}
		config := map[string]any{"defaultProvider": alias}
		if id := text(step["authenticationConfig"]); id != "" {
			s.edit("authentication/config/"+id, func(c map[string]any) { c["config"] = config })
		} else {
			s.raw(http.MethodPost, "authentication/executions/"+text(step["id"])+"/config", map[string]any{"alias": "sign-in-through", "config": config})
		}
		e.signInRealm = realm
		return
	}
	t.Fatal("the Sovereign's sign-in has no step that sends a person on")
}

func (e *orgRealmIT) linksOf(realm, id string) string {
	return string(e.in(realm).raw(http.MethodGet, "users/"+id+"/federated-identity", nil))
}

// refusedAt fails when the person gets into the Organization, or an account
// there with the address has been linked or changed.
func (e *orgRealmIT) refusedAt(t *testing.T, slug, login, email string) {
	t.Helper()
	was := e.account(t, slug, email)
	if claims, _ := e.signIn(t, slug, "blog", "blog-test", login, itPassword); claims != nil {
		t.Errorf("signed in as %v with %v, the account of %s is %s", claims["sub"], claims["groups"], email, was.ID)
	}
	if at, found := e.userOf(e.sovereign, email); !found || at.EmailVerified {
		t.Errorf("precondition: the Sovereign's realm should know the address and nobody's proof of it: %v %+v", found, at)
	}
	if links := e.linksOf(slug, was.ID); links != "[]" {
		t.Errorf("the account of %s is linked: %s", email, links)
	}
	if now := e.account(t, slug, email); !reflect.DeepEqual(now, was) {
		t.Errorf("the account of %s changed: %+v, was %+v", email, now, was)
	}
}

// TestIntegrationOnlyAProvenAddressOpensAnOrganization: a company's own sign-in
// service states its people's addresses and the Sovereign has no proof of them.
// Such an address opens no account of an Organization.
func TestIntegrationOnlyAProvenAddressOpensAnOrganization(t *testing.T) {
	t.Run("the address of another Organization's customer", func(t *testing.T) {
		e := newOrgRealmIT(t)
		const slug = "it-proven-customer"
		e.drop(slug)
		want := OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: itOwner, Group: realmGroupAdmins}}}
		e.ensure(want)
		e.blog(t, slug)
		e.personIn(slug, itCustomer, itPassword)
		company := e.company(t, "first broker login")
		e.in(company).raw(http.MethodPost, "users", e.personOf("stranger", itCustomer, true))
		e.signInThrough(t, itCompany, company)
		e.refusedAt(t, slug, "stranger", itCustomer)
		e.ensure(want)
		e.refusedAt(t, slug, "stranger", itCustomer)
	})

	t.Run("the address of a member without an account at the Sovereign", func(t *testing.T) {
		e := newOrgRealmIT(t)
		const slug = "it-proven-member"
		e.drop(slug)
		want := OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: itOwner, Group: realmGroupAdmins}, {Email: itDev, Group: realmGroupOps}}}
		e.ensure(want)
		e.blog(t, slug)
		e.person(itDev, itPassword)
		if groups, in := e.signsIn(t, slug, itDev, itPassword); !in || !sameGroups(groups, realmGroupOps) {
			t.Fatalf("a member with a proven address: signed in %v with %v", in, groups)
		}
		company := e.company(t, "first broker login")
		e.in(company).raw(http.MethodPost, "users", e.personOf("stranger", itOwner, true))
		e.signInThrough(t, itCompany, company)
		e.refusedAt(t, slug, "stranger", itOwner)
		e.settled(want)
	})

	t.Run("a link from before the rule", func(t *testing.T) {
		e := newOrgRealmIT(t)
		const slug = "it-proven-before"
		e.drop(slug)
		want := OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: itOwner, Group: realmGroupAdmins}}}
		e.ensure(want)
		e.blog(t, slug)
		e.personIn(slug, itCustomer, itPassword)
		e.in(e.sovereign).raw(http.MethodPost, "users", e.personOf("stranger", itCustomer, false))
		at, _ := e.userOf(e.sovereign, itCustomer)
		e.in(slug).raw(http.MethodPost, "users/"+e.account(t, slug, itCustomer).ID+"/federated-identity/"+brokerAlias,
			map[string]any{"identityProvider": brokerAlias, "userId": at.ID, "userName": "stranger"})
		if groups, in := e.signsIn(t, slug, "stranger", itPassword); in {
			t.Errorf("the linked person still signs in with %v", groups)
		}
	})
}

// TestIntegrationACompanyProvesNoAddress: the Sovereign's realm marks an address
// as verified when its holder proved it there. A company's own sign-in service
// cannot set the mark, whatever it states, and cannot take an account that has it.
func TestIntegrationACompanyProvesNoAddress(t *testing.T) {
	e := newOrgRealmIT(t)
	s := e.in(e.sovereign)
	company := e.company(t, "first broker login")
	mapped := func(claim, attribute string) {
		s.raw(http.MethodPost, "identity-provider/instances/"+itCompany+"/mappers", map[string]any{
			"name": claim + "-to-" + attribute, "identityProviderAlias": itCompany, "identityProviderMapper": "oidc-user-attribute-idp-mapper",
			"config": map[string]string{"claim": claim, "user.attribute": attribute, "syncMode": "INHERIT"},
		})
	}
	const slug = "it-proves-none"
	e.drop(slug)
	want := OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: itOwner, Group: realmGroupAdmins}, {Email: itDev, Group: realmGroupOps}}}
	e.ensure(want)
	e.blog(t, slug)
	e.signInThrough(t, itCompany, company)

	t.Run("a claim mapper of the Organization's definition", func(t *testing.T) {
		mapped("email_verified", "emailVerified")
		mapped("email", "email")
		e.in(company).raw(http.MethodPost, "users", e.personOf("stranger", itOwner, true))
		e.refusedAt(t, slug, "stranger", itOwner)
	})

	t.Run("an account the Sovereign made for a member", func(t *testing.T) {
		e.person(itDev, itPassword)
		made, _ := e.userOf(e.sovereign, itDev)
		e.in(company).raw(http.MethodPost, "users", e.personOf("another", itDev, true))
		if claims, _ := e.signIn(t, slug, "blog", "blog-test", "another", itPassword); claims != nil {
			t.Errorf("signed in with %v", claims)
		}
		if links := e.linksOf(e.sovereign, made.ID); links != "[]" {
			t.Errorf("the member's account is linked to the company's person: %s", links)
		}
	})
	e.settled(want)
}

// mailLink is the link of a mail in which Keycloak asks for a proof.
var mailLink = regexp.MustCompile(`https?://[^\s"<>]+/login-actions/action-token[^\s"<>]+`)

// takesMail lets the realm send its mail to this test, over plain SMTP.
func (e *orgRealmIT) takesMail(t *testing.T, realm string) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	links := make(chan string, 8)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			if link := mailLink.FindString(takeMail(conn)); link != "" {
				links <- html.UnescapeString(link)
			}
		}
	}()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	e.in(realm).edit("", func(r map[string]any) {
		r["smtpServer"] = map[string]any{"host": "127.0.0.1", "port": port, "from": "sovereign@example.com", "auth": "false", "starttls": "false", "ssl": "false"}
	})
	e.mailed = func() string {
		t.Helper()
		select {
		case link := <-links:
			return link
		case <-time.After(30 * time.Second):
			t.Fatal("Keycloak sent no mail with a link")
			return ""
		}
	}
}

// takeMail answers one SMTP session and returns the mail's text.
func takeMail(conn net.Conn) string {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	say := func(line string) { _, _ = io.WriteString(conn, line+"\r\n") }
	say("220 mail")
	var mail strings.Builder
	inMail := false
	for lines := bufio.NewScanner(conn); lines.Scan(); {
		line := lines.Text()
		switch command := strings.ToUpper(line); {
		case inMail && line == ".":
			inMail = false
			say("250 taken")
		case inMail:
			mail.WriteString(line + "\r\n")
		case command == "DATA":
			inMail = true
			say("354 go on")
		case command == "QUIT":
			say("221 bye")
			return strings.NewReplacer("=\r\n", "", "=3D", "=").Replace(mail.String())
		default:
			say("250 mail")
		}
	}
	return strings.NewReplacer("=\r\n", "", "=3D", "=").Replace(mail.String())
}
