package controller

// The PartnerClient reconciler: the only writer of a partner's client in an
// Organization's realm. The fingate registrar of the Organization holds no
// credential at Keycloak; it writes a PartnerClient in the Organization's
// namespace and reads the outcome from its status. This reconciler validates
// the request in Go, builds the client from the constants below (only the
// validated redirect URIs and the enabled state come from the request), marks
// every client it makes with an attribute only an admin can write, and refuses
// to touch a client of the derived id that does not carry its mark.
//
// What each side checks. The realm's token endpoint authenticates a partner by
// its certificate's NAME: the subject's CN must equal the client id, under the
// partner authority the gateway trusts. It does not read the registrar's table
// and the client carries no thumbprint. The open-banking API (fingate-api) is
// the only reader of the table: it accepts only a token whose audience names
// it (rule T4; its audience is https://<definitions host>), and it refuses at
// every call a token whose certificate no active row of the registrar's table
// holds (rule T7), a token obtained before the row was revoked included. When
// an application's last active certificate goes or its partner is suspended,
// the registrar asks for the client suspended and this reconciler disables
// it, so the token endpoint issues nothing more for it.
//
// A request's identity never changes: partnerId and applicationId are
// immutable in the kind, the status records the client the object made before
// it is made, a request whose spec names another client is refused, and
// deletion removes the client the status names. The per-Organization maximum
// counts the clients that exist in the realm under this reconciler's mark of
// the Organization's namespace, not objects.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	pcapi "github.com/openova-io/openova/core/controllers/pkg/apis/partnerclient/v1alpha1"
)

const (
	// PartnerClientFinalizer holds a PartnerClient until its client is gone from the realm.
	PartnerClientFinalizer = "orgs.openova.io/partner-client"
	// PartnerClientMarkAttribute is the client attribute that marks a client as made by
	// this reconciler; its value is <namespace>/<name> of the PartnerClient. The realm's
	// client registration service is closed, so only an admin can write an attribute.
	PartnerClientMarkAttribute = "openova.io/partner-client"
	// PartnerClientRole is the client role every partner client defines: the realm
	// profile's client-roles condition binds the FAPI profile to the clients that define
	// it (platform/keycloak/chart/templates/fapi-realm-profile.yaml).
	PartnerClientRole = "open-banking-third-party"
	// PartnerRealmProfile is the realm profile an Organization must hold before a
	// partner client is made in its realm.
	PartnerRealmProfile = "open-banking"
	// partnerSigningAlgorithm and partnerAccessTokenSeconds are the client's fixed
	// signing algorithm and access-token lifespan.
	partnerSigningAlgorithm   = "PS256"
	partnerAccessTokenSeconds = 300
)

// partnerDefaultScopes are the scopes of every token of a partner. partnerProductScopes are
// the scopes a partner asks for, one per kind of API (the security sections of the documents in
// products/fingate/profiles/rw-4.0.0); the realm profile makes them. A token holds only those
// asked for, and fingate-api checks at every call that the product is granted to the partner.
var (
	partnerDefaultScopes = []string{"basic"}
	partnerProductScopes = []string{"accounts", "payments", "fundsconfirmations"}
)

// errClientNotMarked is the answer of the Keycloak side when a client of the derived id
// exists without this reconciler's mark for the object.
var errClientNotMarked = errors.New("the realm holds a client of this id without the mark of this PartnerClient")

// PartnerKeycloak is the Keycloak side of the reconciler.
type PartnerKeycloak interface {
	// EnsurePartnerClient makes or updates the client of rep in realm and its client role
	// PartnerClientRole. A client of the same clientId whose mark attribute is not mark is
	// left untouched and errClientNotMarked is returned.
	EnsurePartnerClient(ctx context.Context, realm, mark string, rep map[string]any) error
	// DeletePartnerClient deletes the client clientID of realm when it carries mark. A
	// missing realm or client is no error; a client with another mark is left untouched.
	DeletePartnerClient(ctx context.Context, realm, clientID, mark string) error
	// PartnerClients returns the mark of every client of realm that carries one, by
	// clientId. A missing realm holds none.
	PartnerClients(ctx context.Context, realm string) (map[string]string, error)
}

// PartnerClientReconciler reconciles PartnerClient objects.
type PartnerClientReconciler struct {
	client.Client
	Keycloak PartnerKeycloak
	Log      logr.Logger
}

// SetupWithManager watches PartnerClient objects and the Organizations they name: an
// Organization whose realm profile becomes active wakes the objects of its namespace.
func (r *PartnerClientReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("partnerclient").
		For(&pcapi.PartnerClient{}).
		Watches(&orgapi.Organization{}, handler.EnqueueRequestsFromMapFunc(r.forOrganization)).
		Complete(r)
}

func (r *PartnerClientReconciler) forOrganization(ctx context.Context, o client.Object) []reconcile.Request {
	var list pcapi.PartnerClientList
	if err := r.List(ctx, &list, client.InNamespace(o.GetName())); err != nil {
		r.Log.Error(err, "list partner clients", "namespace", o.GetName())
		return nil
	}
	out := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}})
	}
	return out
}

// PartnerClientID is the client id of a partner's application in an Organization: the
// common name of its certificates, <partner>.<application>.<namespace>.
func PartnerClientID(namespace, partnerID, applicationID string) string {
	return partnerID + "." + applicationID + "." + namespace
}

// Reconcile handles one PartnerClient in one pass.
func (r *PartnerClientReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var pc pcapi.PartnerClient
	if err := r.Get(ctx, req.NamespacedName, &pc); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	clientID := PartnerClientID(pc.Namespace, pc.Spec.PartnerID, pc.Spec.ApplicationID)
	mark := pc.Namespace + "/" + pc.Name
	realm, host, orgReason, err := r.realm(ctx, pc.Namespace)
	if err != nil {
		return ctrl.Result{}, err
	}

	if !pc.DeletionTimestamp.IsZero() {
		if !controllerutil.ContainsFinalizer(&pc, PartnerClientFinalizer) {
			return ctrl.Result{}, nil
		}
		// An Organization being deleted takes its whole realm back; otherwise the
		// client this object made (the one its status names, whatever the spec
		// says now) goes first, then the finalizer. A failed delete keeps both.
		if made := pc.Status.ClientID; made != "" && realm != "" && orgReason != pcapi.ReasonNoOrganization {
			if err := r.Keycloak.DeletePartnerClient(ctx, realm, made, mark); err != nil {
				return ctrl.Result{}, err
			}
		}
		controllerutil.RemoveFinalizer(&pc, PartnerClientFinalizer)
		return ctrl.Result{}, r.Update(ctx, &pc)
	}
	if controllerutil.AddFinalizer(&pc, PartnerClientFinalizer) {
		if err := r.Update(ctx, &pc); err != nil {
			return ctrl.Result{}, err
		}
	}

	if made := pc.Status.ClientID; made != "" && made != clientID {
		return ctrl.Result{}, r.setStatus(ctx, &pc, metav1.ConditionFalse, pcapi.ReasonIdentityChanged,
			"partnerId and applicationId cannot change: this object made the client "+made+"; delete it and write a new one")
	}
	if reason, msg := ValidatePartnerClient(&pc.Spec); reason != "" {
		return ctrl.Result{}, r.setStatus(ctx, &pc, metav1.ConditionFalse, reason, msg)
	}
	if orgReason != "" {
		return ctrl.Result{}, r.setStatus(ctx, &pc, metav1.ConditionFalse, orgReason, orgMessage(orgReason))
	}
	marks, err := r.Keycloak.PartnerClients(ctx, realm)
	if err != nil {
		return ctrl.Result{}, err
	}
	// A client that already exists under this object's mark is always reconciled, so a
	// suspension still reaches it when the realm holds more than the maximum (a lowered
	// maximum, a marked client added by hand); only a client still to be made is counted.
	if marks[clientID] != mark && countMarked(marks, pc.Namespace, clientID) >= pcapi.MaxClientsPerOrganization {
		return ctrl.Result{}, r.setStatus(ctx, &pc, metav1.ConditionFalse, pcapi.ReasonTooManyClients,
			"the Organization holds "+strconv.Itoa(pcapi.MaxClientsPerOrganization)+" partner clients, the most it may hold")
	}
	// The status names the client before it is made, so a deletion that follows a
	// failure half way still knows what to remove.
	if pc.Status.ClientID == "" {
		pc.Status.ClientID = clientID
		if err := r.Status().Update(ctx, &pc); err != nil {
			return ctrl.Result{}, err
		}
	}
	err = r.Keycloak.EnsurePartnerClient(ctx, realm, mark, PartnerClientRepresentation(clientID, mark, host, &pc.Spec))
	if errors.Is(err, errClientNotMarked) {
		return ctrl.Result{}, r.setStatus(ctx, &pc, metav1.ConditionFalse, pcapi.ReasonClientNotMarked, errClientNotMarked.Error())
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	msg := "the client is enabled"
	if pc.Spec.State == pcapi.StateSuspended {
		msg = "the client is disabled: the request is suspended"
	}
	return ctrl.Result{}, r.setStatus(ctx, &pc, metav1.ConditionTrue, pcapi.ReasonReady, msg)
}

// countMarked counts the clients of the realm marked by a PartnerClient of namespace,
// other than clientID: the clients that exist for the Organization.
func countMarked(marks map[string]string, namespace, clientID string) int {
	n := 0
	for id, m := range marks {
		if id != clientID && strings.HasPrefix(m, namespace+"/") {
			n++
		}
	}
	return n
}

// realm returns the realm of the Organization the namespace belongs to, the public host of
// its fingate-api, and the refusal reason when no partner client may be made there yet. An
// Organization's name is its slug, which is also its namespace.
func (r *PartnerClientReconciler) realm(ctx context.Context, namespace string) (realm, host, reason string, err error) {
	var org orgapi.Organization
	if err := r.Get(ctx, types.NamespacedName{Name: namespace}, &org); err != nil {
		if apierrors.IsNotFound(err) {
			return "", "", pcapi.ReasonNoOrganization, nil
		}
		return "", "", "", err
	}
	if !org.DeletionTimestamp.IsZero() {
		return org.Status.PerOrgRealm.RealmName, "", pcapi.ReasonNoOrganization, nil
	}
	realm = org.Status.PerOrgRealm.RealmName
	host = fingateHost(&org)
	if realm == "" || host == "" || org.Annotations[RealmProfileAnnotation] != PartnerRealmProfile {
		return realm, host, pcapi.ReasonProfileNotActive, nil
	}
	for _, c := range org.Status.Conditions {
		if c.Type == realmProfileConditionType {
			if c.Status == "True" {
				return realm, host, "", nil
			}
			break
		}
	}
	return realm, host, pcapi.ReasonProfileNotActive, nil
}

// fingateHost is the public host of the Organization's fingate-api, "" for an Organization
// without a domain of its own, which cannot install the product: the hostnameTemplate
// fingate.{{.OrgDomain}} of products/fingate/blueprint.yaml, whose label is the one the
// Organization lists in its passthrough hosts.
func fingateHost(org *orgapi.Organization) string {
	tp := org.Spec.TenantPublic
	if strings.TrimSpace(tp.ParentDomain) == "" {
		return ""
	}
	subdomain := tp.Subdomain
	if strings.TrimSpace(subdomain) == "" {
		subdomain = org.Spec.Slug
	}
	return gitops.AuthzProductHost + "." + orgConsoleTLSNamesFor(subdomain, tp.ParentDomain).OrgZone
}

func orgMessage(reason string) string {
	if reason == pcapi.ReasonNoOrganization {
		return "no Organization owns this namespace"
	}
	return "the Organization has no domain of its own, or its realm does not hold the realm profile " + PartnerRealmProfile + " in full"
}

// setStatus writes the Ready condition and observedGeneration, and writes nothing when
// the status already says so. It never changes clientId: that names the client the
// object made, which only its deletion removes.
func (r *PartnerClientReconciler) setStatus(ctx context.Context, pc *pcapi.PartnerClient, status metav1.ConditionStatus, reason, msg string) error {
	before := pc.DeepCopy().Status
	pc.Status.ObservedGeneration = pc.Generation
	meta.SetStatusCondition(&pc.Status.Conditions, metav1.Condition{
		Type: pcapi.ConditionReady, Status: status, Reason: reason, Message: msg, ObservedGeneration: pc.Generation,
	})
	if equality.Semantic.DeepEqual(before, pc.Status) {
		return nil
	}
	return r.Status().Update(ctx, pc)
}

func validIDs(s *pcapi.PartnerClientSpec) bool {
	return pcapi.IDPattern.MatchString(s.PartnerID) && pcapi.IDPattern.MatchString(s.ApplicationID)
}

// ValidatePartnerClient checks a request in Go, whatever the definition admitted. It
// returns the refusal reason and a plain message, or "" when the request is valid.
func ValidatePartnerClient(s *pcapi.PartnerClientSpec) (string, string) {
	if !validIDs(s) {
		return pcapi.ReasonInvalidID, "partnerId and applicationId must match " + pcapi.IDPattern.String()
	}
	if s.CertificateThumbprint != "" && !pcapi.ThumbprintPattern.MatchString(s.CertificateThumbprint) {
		return pcapi.ReasonInvalidThumb, "certificateThumbprint must be the base64url SHA-256 of a certificate"
	}
	if s.State != pcapi.StateActive && s.State != pcapi.StateSuspended {
		return pcapi.ReasonInvalidState, "state must be active or suspended"
	}
	if len(s.RedirectURIs) == 0 || len(s.RedirectURIs) > pcapi.MaxRedirectURIs {
		return pcapi.ReasonInvalidRedirect, "a request names between 1 and " + strconv.Itoa(pcapi.MaxRedirectURIs) + " redirect URIs"
	}
	seen := map[string]bool{}
	for _, raw := range s.RedirectURIs {
		if why := redirectURIFault(raw); why != "" {
			return pcapi.ReasonInvalidRedirect, fmt.Sprintf("redirect URI %q %s", truncate(raw, 80), why)
		}
		if seen[raw] {
			return pcapi.ReasonInvalidRedirect, fmt.Sprintf("redirect URI %q is named twice", truncate(raw, 80))
		}
		seen[raw] = true
	}
	return "", ""
}

func redirectURIFault(raw string) string {
	if len(raw) > pcapi.MaxRedirectURILength {
		return "is longer than " + strconv.Itoa(pcapi.MaxRedirectURILength) + " characters"
	}
	if strings.Contains(raw, "*") {
		return "holds a wildcard"
	}
	if strings.Contains(raw, "#") {
		return "holds a fragment"
	}
	if strings.ContainsFunc(raw, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }) {
		return "holds a space or a control character"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "is no URI"
	}
	if u.Scheme != "https" || u.Opaque != "" {
		return "is not https"
	}
	if u.Host == "" || u.Hostname() == "" {
		return "names no host"
	}
	if u.User != nil {
		return "carries user information"
	}
	return ""
}

// PartnerClientRepresentation is the whole client the reconciler writes. Every field is
// a constant except the client id derived from the namespace, the partner and the
// application, the validated redirect URIs, the mark, the enabled state and host, the
// Organization's fingate-api, which every access token names as its audience. The service
// account is the client-credentials grant that opens a consent; it holds no role, since
// fullScopeAllowed is false. The mapper fapi-consent-claim writes the consent authorised in the
// login, so a client-credentials token carries none. The token endpoint authenticates the
// partner by x509.subjectdn, the certificate's name; the request's thumbprint is the
// registrar's table's and is not written here.
func PartnerClientRepresentation(clientID, mark, host string, s *pcapi.PartnerClientSpec) map[string]any {
	return map[string]any{
		"clientId":                  clientID,
		"name":                      clientID,
		"enabled":                   s.State == pcapi.StateActive,
		"protocol":                  "openid-connect",
		"publicClient":              false,
		"bearerOnly":                false,
		"consentRequired":           false,
		"standardFlowEnabled":       true,
		"implicitFlowEnabled":       false,
		"directAccessGrantsEnabled": false,
		"serviceAccountsEnabled":    true,
		"fullScopeAllowed":          false,
		"redirectUris":              append([]string{}, s.RedirectURIs...),
		"webOrigins":                []string{},
		"clientAuthenticatorType":   "client-x509",
		"defaultClientScopes":       append([]string{}, partnerDefaultScopes...),
		"optionalClientScopes":      append([]string{}, partnerProductScopes...),
		"protocolMappers": []any{
			partnerMapper("fingate audience", "oidc-audience-mapper", map[string]string{
				"included.custom.audience": "https://" + host, "access.token.claim": "true", "id.token.claim": "false",
				"introspection.token.claim": "true"}),
			partnerMapper("open-banking consent", "fapi-consent-claim", map[string]string{
				"access.token.claim": "true", "id.token.claim": "true"}),
		},
		"attributes": map[string]string{
			"tls.client.certificate.bound.access.tokens": "true",
			"pkce.code.challenge.method":                 "S256",
			"require.pushed.authorization.requests":      "true",
			"oauth2.device.authorization.grant.enabled":  "false",
			"oidc.ciba.grant.enabled":                    "false",
			"access.token.lifespan":                      strconv.Itoa(partnerAccessTokenSeconds),
			"access.token.signed.response.alg":           partnerSigningAlgorithm,
			"id.token.signed.response.alg":               partnerSigningAlgorithm,
			"request.object.signature.alg":               partnerSigningAlgorithm,
			"token.endpoint.auth.signing.alg":            partnerSigningAlgorithm,
			"x509.subjectdn":                             "CN=" + clientID,
			"x509.allow.regex.pattern.comparison":        "false",
			PartnerClientMarkAttribute:                   mark,
		},
	}
}

func partnerMapper(name, kind string, config map[string]string) map[string]any {
	return map[string]any{"name": name, "protocol": "openid-connect", "protocolMapper": kind, "config": config}
}

// kcClientRef is the part of a client the reconciler reads back.
type kcClientRef struct {
	ID         string            `json:"id"`
	ClientID   string            `json:"clientId"`
	Attributes map[string]string `json:"attributes"`
}

// partnerClientsPage is the page size of the realm's client list.
const partnerClientsPage = 100

// PartnerClients implements PartnerKeycloak: it pages through the realm's clients.
func (k *LiveKeycloak) PartnerClients(ctx context.Context, realm string) (map[string]string, error) {
	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for first := 0; ; first += partnerClientsPage {
		body, err := k.adminDo(ctx, tok, http.MethodGet,
			url.PathEscape(realm)+"/clients?first="+strconv.Itoa(first)+"&max="+strconv.Itoa(partnerClientsPage), nil)
		if adminNotFound(err) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		var page []kcClientRef
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, fmt.Errorf("keycloak: decode clients of %s: %w", realm, err)
		}
		for _, c := range page {
			if m := c.Attributes[PartnerClientMarkAttribute]; m != "" {
				out[c.ClientID] = m
			}
		}
		if len(page) < partnerClientsPage {
			return out, nil
		}
	}
}

func adminNotFound(err error) bool {
	return err != nil && strings.Contains(err.Error(), ": HTTP 404")
}

// findClient returns the client of realm with clientID, or nil.
func (k *LiveKeycloak) findClient(ctx context.Context, tok, realm, clientID string) (*kcClientRef, error) {
	body, err := k.adminDo(ctx, tok, http.MethodGet, url.PathEscape(realm)+"/clients?clientId="+url.QueryEscape(clientID), nil)
	if err != nil {
		return nil, err
	}
	var found []kcClientRef
	if err := json.Unmarshal(body, &found); err != nil {
		return nil, fmt.Errorf("keycloak: decode clients of %s: %w", realm, err)
	}
	if len(found) == 0 {
		return nil, nil
	}
	return &found[0], nil
}

// EnsurePartnerClient implements PartnerKeycloak.
func (k *LiveKeycloak) EnsurePartnerClient(ctx context.Context, realm, mark string, rep map[string]any) error {
	clientID, _ := rep["clientId"].(string)
	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return err
	}
	base := url.PathEscape(realm) + "/clients"
	existing, err := k.findClient(ctx, tok, realm, clientID)
	if err != nil {
		return err
	}
	if existing != nil && existing.Attributes[PartnerClientMarkAttribute] != mark {
		return errClientNotMarked
	}
	if existing == nil {
		if _, err := k.adminDo(ctx, tok, http.MethodPost, base, rep); err != nil {
			return err
		}
		if existing, err = k.findClient(ctx, tok, realm, clientID); err != nil {
			return err
		}
		if existing == nil {
			return fmt.Errorf("keycloak: client %s of %s is missing after its creation", clientID, realm)
		}
	} else {
		if _, err := k.adminDo(ctx, tok, http.MethodPut, base+"/"+url.PathEscape(existing.ID), rep); err != nil {
			return err
		}
	}
	// An update of the client is not relied on for its mappers and its scopes: each list has a
	// resource of its own, compared here on every reconcile.
	clientPath := base + "/" + url.PathEscape(existing.ID)
	mappers, _ := rep["protocolMappers"].([]any)
	if err := k.syncNamed(ctx, tok, clientPath+"/protocol-mappers/models", mappers); err != nil {
		return err
	}
	for kind, key := range map[string]string{"default": "defaultClientScopes", "optional": "optionalClientScopes"} {
		scopes, _ := rep[key].([]string)
		if err := k.addClientScopes(ctx, tok, url.PathEscape(realm)+"/client-scopes", clientPath+"/"+kind+"-client-scopes", scopes); err != nil {
			return err
		}
	}
	rolePath := clientPath + "/roles"
	_, err = k.adminDo(ctx, tok, http.MethodGet, rolePath+"/"+url.PathEscape(PartnerClientRole), nil)
	if adminNotFound(err) {
		_, err = k.adminDo(ctx, tok, http.MethodPost, rolePath, map[string]any{"name": PartnerClientRole})
	}
	return err
}

// addClientScopes gives the client's scope list at path the realm's scopes of the names it
// lacks. A name the realm does not hold is an error: the client's tokens would lack the scope
// without a word.
func (k *LiveKeycloak) addClientScopes(ctx context.Context, tok, realmScopes, path string, names []string) error {
	have, err := k.namedList(ctx, tok, path)
	if err != nil {
		return err
	}
	var offered map[string]map[string]any
	for _, name := range names {
		if _, ok := have[name]; ok {
			continue
		}
		if offered == nil {
			if offered, err = k.namedList(ctx, tok, realmScopes); err != nil {
				return err
			}
		}
		id, _ := offered[name]["id"].(string)
		if id == "" {
			return fmt.Errorf("keycloak: %s holds no client scope %s", realmScopes, name)
		}
		if _, err := k.adminDo(ctx, tok, http.MethodPut, path+"/"+url.PathEscape(id), nil); err != nil {
			return err
		}
	}
	return nil
}

// DeletePartnerClient implements PartnerKeycloak.
func (k *LiveKeycloak) DeletePartnerClient(ctx context.Context, realm, clientID, mark string) error {
	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		return err
	}
	existing, err := k.findClient(ctx, tok, realm, clientID)
	if adminNotFound(err) || (err == nil && existing == nil) {
		return nil
	}
	if err != nil {
		return err
	}
	if existing.Attributes[PartnerClientMarkAttribute] != mark {
		return nil
	}
	_, err = k.adminDo(ctx, tok, http.MethodDelete, url.PathEscape(realm)+"/clients/"+url.PathEscape(existing.ID), nil)
	if adminNotFound(err) {
		return nil
	}
	return err
}
