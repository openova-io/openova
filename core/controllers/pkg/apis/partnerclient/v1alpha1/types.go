// Package v1alpha1 defines PartnerClient (orgs.openova.io/v1alpha1), the
// request of an Organization's partner registrar for the sign-in client of
// one partner application. It mirrors
// products/catalyst/chart/crds/partnerclient.yaml one to one; if either side
// changes, both change in the same pull request.
//
// The object lives in the Organization's namespace. The registrar writes it
// as a projection of its own table (it holds no credential at the sign-in
// service); the organization controller, the only writer of the
// Organization's realm, validates the request, builds the client from
// constants and writes the outcome to the status.
package v1alpha1

import (
	"regexp"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// GroupVersion is the API group and version of the kind.
var GroupVersion = schema.GroupVersion{Group: "orgs.openova.io", Version: "v1alpha1"}

// SchemeBuilder adds the kind to a runtime.Scheme.
var SchemeBuilder = runtime.NewSchemeBuilder(addKnownTypes)

// AddToScheme registers PartnerClient{,List} with a Scheme.
var AddToScheme = SchemeBuilder.AddToScheme

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(GroupVersion, &PartnerClient{}, &PartnerClientList{})
	metav1.AddToGroupVersion(scheme, GroupVersion)
	return nil
}

// Resource is the plural the registrar's Role names.
const Resource = "partnerclients"

// The request's limits. The definition file carries the same patterns and
// limits, so the API server refuses what the controller would refuse; the
// controller checks again in Go because the definition is not the only way
// an object reaches it (a definition loaded without its schema, an older one).
const (
	// MaxRedirectURIs is the most redirect URIs one client may carry.
	MaxRedirectURIs = 8
	// MaxClientsPerOrganization is the most partner clients one
	// Organization may hold; the request past it is refused.
	MaxClientsPerOrganization = 200
	// MaxRedirectURILength bounds one redirect URI.
	MaxRedirectURILength = 512
)

var (
	// IDPattern is the form of a partner and an application identifier (the
	// registrar's definitions use the same).
	IDPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,40}$`)
	// ThumbprintPattern is a certificate's SHA-256 thumbprint, base64url
	// without padding (x5t#S256).
	ThumbprintPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

// State is the registrar's wish for the client.
type State string

// The two states. A suspended client is disabled at the sign-in service.
const (
	StateActive    State = "active"
	StateSuspended State = "suspended"
)

// PartnerClient is the namespaced request.
type PartnerClient struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PartnerClientSpec   `json:"spec"`
	Status PartnerClientStatus `json:"status,omitempty"`
}

// PartnerClientList is the list wrapper.
type PartnerClientList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PartnerClient `json:"items"`
}

// PartnerClientSpec carries ONLY what the registrar may choose. Every other
// property of the client is a constant of the controller.
type PartnerClientSpec struct {
	// PartnerID and ApplicationID are the request's identity: the API server
	// refuses a change of either (self == oldSelf), and the controller refuses
	// one that reaches it another way.
	PartnerID     string   `json:"partnerId"`
	ApplicationID string   `json:"applicationId"`
	RedirectURIs  []string `json:"redirectUris"`
	// CertificateThumbprint is the pin of the application's newest certificate,
	// as the registrar's table records it. It does not reach the sign-in
	// service, which authenticates a partner by the certificate's name; only
	// the open-banking API reads the table.
	CertificateThumbprint string `json:"certificateThumbprint,omitempty"`
	State                 State  `json:"state"`
}

// PartnerClientStatus is written by the organization controller only.
type PartnerClientStatus struct {
	// ClientID is the client this object made at the sign-in service,
	// written before the client is made; deletion removes this client, not
	// the one the current spec would name.
	ClientID           string             `json:"clientId,omitempty"`
	ObservedGeneration int64              `json:"observedGeneration,omitempty"`
	Conditions         []metav1.Condition `json:"conditions,omitempty"`
}

// ConditionReady is the one condition: True when the client stands as the
// spec asks, False with the refusal's reason, Unknown while the sign-in
// service could not be reached.
const ConditionReady = "Ready"

// The reasons of the Ready condition.
const (
	ReasonReady            = "Ready"
	ReasonPending          = "Pending"
	ReasonInvalidID        = "InvalidIdentifier"
	ReasonInvalidRedirect  = "InvalidRedirectURI"
	ReasonInvalidThumb     = "InvalidThumbprint"
	ReasonInvalidState     = "InvalidState"
	ReasonTooManyClients   = "TooManyClients"
	ReasonClientNotMarked  = "ClientNotMarked"
	ReasonNoOrganization   = "NoOrganization"
	ReasonProfileNotActive = "ProfileNotActive"
	ReasonIdentityChanged  = "IdentityChanged"
)

// DeepCopyInto copies the receiver into out.
func (in *PartnerClient) DeepCopyInto(out *PartnerClient) {
	*out = *in
	out.TypeMeta = in.TypeMeta
	in.ObjectMeta.DeepCopyInto(&out.ObjectMeta)
	out.Spec = in.Spec
	if in.Spec.RedirectURIs != nil {
		out.Spec.RedirectURIs = append([]string(nil), in.Spec.RedirectURIs...)
	}
	out.Status = in.Status
	if in.Status.Conditions != nil {
		out.Status.Conditions = make([]metav1.Condition, len(in.Status.Conditions))
		for i := range in.Status.Conditions {
			in.Status.Conditions[i].DeepCopyInto(&out.Status.Conditions[i])
		}
	}
}

// DeepCopy returns a copy of the receiver.
func (in *PartnerClient) DeepCopy() *PartnerClient {
	if in == nil {
		return nil
	}
	out := new(PartnerClient)
	in.DeepCopyInto(out)
	return out
}

// DeepCopyObject implements runtime.Object.
func (in *PartnerClient) DeepCopyObject() runtime.Object {
	if c := in.DeepCopy(); c != nil {
		return c
	}
	return nil
}

// DeepCopyObject implements runtime.Object.
func (in *PartnerClientList) DeepCopyObject() runtime.Object {
	if in == nil {
		return nil
	}
	out := new(PartnerClientList)
	*out = *in
	if in.RemainingItemCount != nil {
		n := *in.RemainingItemCount
		out.RemainingItemCount = &n
	}
	if in.Items != nil {
		out.Items = make([]PartnerClient, len(in.Items))
		for i := range in.Items {
			in.Items[i].DeepCopyInto(&out.Items[i])
		}
	}
	return out
}
