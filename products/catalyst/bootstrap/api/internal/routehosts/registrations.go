package routehosts

import (
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// Register fills the part of the owners that the tenant registry knows: the
// console host of the Organization orgRef names, and those of every other one.
func (o *Owners) Register(regs []store.TenantRegistration, orgRef string) {
	o.ConsoleHost = ConsoleHost(regs, o.Namespace, orgRef)
	o.Registered = map[string]string{}
	for _, reg := range regs {
		if reg.TenantKind == store.TenantKindOrg {
			o.Registered[reg.Host] = reg.OrganizationNamespace
		}
	}
}

// ConsoleHost resolves the public console host of an Organization
// (console.<slug>.<parent domain>) from the tenant registry. The ref arrives
// in several forms: the real namespace (org-<uuid> or the slug), a bare slug,
// or the dotted zone of the Organization. In order of preference:
//
//  1. the registration's namespace is namespace, the one the ref stands for;
//  2. the slug of the registration's host is the first label of the ref.
//
// Only rows of Organizations take part. Two matches of one kind give the
// smaller host, so the answer does not depend on the order of the registry.
// No match gives "", and the caller leaves its value out.
func ConsoleHost(regs []store.TenantRegistration, namespace, orgRef string) string {
	ref := strings.ToLower(strings.TrimSpace(orgRef))
	if ref == "" {
		return ""
	}
	slug, _, _ := strings.Cut(ref, ".")
	nsMatch, slugMatch := "", ""
	for _, reg := range regs {
		host := strings.ToLower(strings.TrimSpace(reg.Host))
		if reg.TenantKind != store.TenantKindOrg || host == "" {
			continue
		}
		if ns := strings.ToLower(strings.TrimSpace(reg.OrganizationNamespace)); ns != "" && ns == namespace {
			if nsMatch == "" || host < nsMatch {
				nsMatch = host
			}
			continue
		}
		if slug != "" && OrgSlug(host) == slug && (slugMatch == "" || host < slugMatch) {
			slugMatch = host
		}
	}
	if nsMatch != "" {
		return nsMatch
	}
	return slugMatch
}

// OrgSlug extracts the slug of an Organization from one of its hosts: the
// label after the service label, "demo" for console.demo.example.org. It
// returns "" when the host has no service label it knows or too few labels.
func OrgSlug(host string) string {
	labels := strings.Split(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), "."), ".")
	if len(labels) < 3 {
		return ""
	}
	switch labels[0] {
	case "console", "api", "marketplace", "auth":
		return labels[1]
	}
	return ""
}
