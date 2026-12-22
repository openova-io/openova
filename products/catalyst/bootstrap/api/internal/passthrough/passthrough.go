// Package passthrough makes the install of an Application whose Blueprint serves a host of the
// Organization's own domain by TLS passthrough the writer of that host's label in the
// Organization's spec.tenantPublic.passthroughHosts.
//
// The organization-controller holds a passthrough listener console-tls-<slug>-<label> on the
// console Gateway for each label the Organization lists, and the Application's TLSRoute attaches to
// it (bp-fingate: the open-banking resource server terminates TLS itself, because it authenticates
// partners by their client certificates). The label is written through the Organization's file in
// Git, as every other change of an Organization's spec (intent.UpdateOrganization), never by a
// patch of the live object. The same commit asks for the realm profile of the open-banking product
// when the label is that product's.
package passthrough

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// MaxHosts is maxItems of spec.tenantPublic.passthroughHosts in the Organization CRD.
const MaxHosts = 4

// labelRE is the item pattern of spec.tenantPublic.passthroughHosts.
var labelRE = regexp.MustCompile(`^[a-z0-9]{1,63}$`)

// openBankingLabel is the label of the open-banking product's host. The organization-controller
// takes it as the Organization's declaration of that product (gitops.AuthzProductHost).
const openBankingLabel = "fingate"

// realmProfileAnnotation asks the organization-controller to give the Organization's realm the
// realm profile it names (RealmProfileAnnotation of core/controllers/organization, which this
// module cannot import). openBankingProfile is the one the partners' clients and the consent step
// of the open-banking product need: without it the controller makes no partner client.
const (
	realmProfileAnnotation = "orgs.openova.io/realm-profile"
	openBankingProfile     = "open-banking"
)

// errListed ends an update of an Organization that holds all it would write already.
var errListed = errors.New("the Organization lists every passthrough label")

// Port is the public port of the console Gateway's HTTPS listener, the only port its passthrough
// listener serves. An endpoint on another port (bp-stalwart-tenant's smtp 587 and imap 993 on
// mail.{{.OrgDomain}}) is not one of its hosts.
const Port = 443

// Endpoint is the part of an item of a Blueprint's spec.endpoints that decides a passthrough host.
type Endpoint struct {
	HostnameTemplate string `json:"hostnameTemplate"`
	Port             int    `json:"port,omitempty"`
	Protocol         string `json:"protocol,omitempty"`
	TLS              *bool  `json:"tls,omitempty"`
	Visibility       string `json:"visibility,omitempty"`
}

// Labels are the labels of the endpoints served by TLS passthrough on a host of the
// Organization's own domain: port 443, protocol tcp, tls true, visibility public and a
// hostnameTemplate <label>.{{.OrgDomain}}. "console" is the Organization's own console host and is
// never one.
func Labels(endpoints []Endpoint) []string {
	var labels []string
	for _, e := range endpoints {
		if e.Port != Port || e.Protocol != "tcp" || e.TLS == nil || !*e.TLS || e.Visibility != "public" {
			continue
		}
		label, rest, ok := strings.Cut(strings.TrimSpace(e.HostnameTemplate), ".")
		if !ok || !slices.Contains([]string{"{{.OrgDomain}}", "{{ .OrgDomain }}", "{OrgDomain}"}, rest) {
			continue
		}
		if labelRE.MatchString(label) && label != "console" && !slices.Contains(labels, label) {
			labels = append(labels, label)
		}
	}
	return labels
}

// add adds labels to spec.tenantPublic.passthroughHosts of the Organization's file, and the
// annotation realmProfileAnnotation when the open-banking product's label is one of them. The
// Organization must have a domain of its own (spec.tenantPublic.parentDomain): the listener serves
// <label>.<subdomain>.<parentDomain>. More labels than the CRD allows is a refusal. Both refusals
// are an *intent.SchemaError, which the install answers 422.
func add(obj *unstructured.Unstructured, labels []string) error {
	if domain, _, _ := unstructured.NestedString(obj.Object, "spec", "tenantPublic", "parentDomain"); strings.TrimSpace(domain) == "" {
		return &intent.SchemaError{Kind: "Organization", Name: obj.GetName(), Errors: field.ErrorList{field.Required(field.NewPath("spec", "tenantPublic", "parentDomain"),
			fmt.Sprintf("the Organization has no domain of its own, so the host %s.<its domain> cannot be served", strings.Join(labels, ", ")))}}
	}
	have, _, err := unstructured.NestedStringSlice(obj.Object, "spec", "tenantPublic", "passthroughHosts")
	if err != nil {
		return fmt.Errorf("spec.tenantPublic.passthroughHosts of Organization %s: %w", obj.GetName(), err)
	}
	next := slices.Clone(have)
	for _, l := range labels {
		if !slices.Contains(next, l) {
			next = append(next, l)
		}
	}
	ann := obj.GetAnnotations()
	ask := slices.Contains(labels, openBankingLabel) && ann[realmProfileAnnotation] != openBankingProfile
	if len(next) == len(have) && !ask {
		return errListed
	}
	if len(next) > MaxHosts {
		return &intent.SchemaError{Kind: "Organization", Name: obj.GetName(), Errors: field.ErrorList{field.TooMany(field.NewPath("spec", "tenantPublic", "passthroughHosts"), len(next), MaxHosts)}}
	}
	if ask {
		if ann == nil {
			ann = map[string]string{}
		}
		ann[realmProfileAnnotation] = openBankingProfile
		obj.SetAnnotations(ann)
	}
	return unstructured.SetNestedStringSlice(obj.Object, next, "spec", "tenantPublic", "passthroughHosts")
}

// Write commits labels into the file of Organization org; nothing when labels is empty or the
// file holds them and what they ask for already. A failure refuses the install: without the listener the host is not
// served. An Organization without a file is gitwrite.ErrNotFound, which the install answers 404.
func Write(ctx context.Context, orgDeps func(context.Context) (intent.Deps, error), org string, labels []string, author gitwrite.Identity) error {
	if len(labels) == 0 {
		return nil
	}
	d, err := intent.OrganizationsReady(ctx, orgDeps)
	if err != nil {
		return err
	}
	_, err = intent.UpdateOrganization(ctx, d, org, "", func(obj *unstructured.Unstructured) error {
		return add(obj, labels)
	}, author, gitwrite.ViaAPI)
	switch {
	case err == nil, errors.Is(err, errListed):
		return nil
	case errors.Is(err, gitwrite.ErrNotFound):
		return fmt.Errorf("organization %s has no file in Git, so its passthrough host %s cannot be written: %w", org, strings.Join(labels, ", "), err)
	}
	return err
}

// Install writes the passthrough labels of endpoints, the items of a Blueprint's spec.endpoints,
// into the file of Organization org, then runs commit, the commit of the Application. A refused
// write refuses the install before commit runs.
func Install[E any](ctx context.Context, orgDeps func(context.Context) (intent.Deps, error), org string, endpoints []E, author gitwrite.Identity, commit func() (intent.Outcome, error)) (intent.Outcome, error) {
	var eps []Endpoint
	b, err := json.Marshal(endpoints)
	if err == nil {
		err = json.Unmarshal(b, &eps)
	}
	if err != nil {
		return intent.Outcome{}, fmt.Errorf("the endpoints of the Blueprint: %w", err)
	}
	if err := Write(ctx, orgDeps, org, Labels(eps), author); err != nil {
		return intent.Outcome{}, err
	}
	return commit()
}
