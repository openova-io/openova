// Package handler — organization_dns.go: the DNS check of the Organization
// tenant pipeline (issue #804).
//
// The pipeline writes no DNS record (CTL-202): the organization-controller is
// the one writer of an Organization's names (the DNS step of
// core/controllers/organization/internal/controller/tenant_dns.go, with its
// condition DNSReady), for every Organization whatever door created it.
//
// What stays here is the BYO check: for an Organization on its own domain the
// pipeline resolves `console.<byo_domain>` and confirms the CNAME target is the
// Sovereign or a parent domain of its pool. A failed lookup or mismatched
// target is surfaced as a structured error so the wizard UI can render "your
// CNAME doesn't point here yet" without a chat-with-support loop. The
// Organization record carries no own domain, so the controller cannot check it.
package handler

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
)

// DefaultOrganizationDNSChecker is the production OrganizationDNSChecker. It
// wraps net.LookupCNAME for BYO validation.
type DefaultOrganizationDNSChecker struct {
	// Resolver — net resolver used for BYO CNAME lookups. Defaults to
	// net.DefaultResolver; tests inject a stub that returns canned
	// responses without hitting the live DNS root.
	Resolver Resolver
}

// Resolver is the narrow interface the BYO validator needs.
// net.DefaultResolver satisfies it.
type Resolver interface {
	LookupCNAME(ctx context.Context, host string) (string, error)
}

// ValidateBYOCNAME implements OrganizationDNSChecker. Resolves
// `console.<byo_domain>` and confirms its CNAME target ends with one
// of the operator-supplied accepted targets (or, with no targets, the
// legacy single-target path). The multi-target shape backs epic #825
// (multi-domain Sovereign) where any parent in the role:org-pool list
// is a valid CNAME target.
func (p DefaultOrganizationDNSChecker) ValidateBYOCNAME(ctx context.Context, byoDomain, legacyTarget string, acceptedTargets ...string) error {
	resolver := p.Resolver
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	host := "console." + strings.Trim(byoDomain, ".")
	target, err := resolver.LookupCNAME(ctx, host)
	if err != nil {
		return fmt.Errorf("resolve CNAME for %s: %w", host, err)
	}
	target = strings.Trim(strings.ToLower(target), ".")
	// Build the candidate list: the supplied accepted targets (multi-
	// domain pool) plus the legacy single target as a fallback.
	candidates := make([]string, 0, len(acceptedTargets)+1)
	for _, c := range acceptedTargets {
		c = strings.Trim(strings.ToLower(c), ".")
		if c != "" {
			candidates = append(candidates, c)
		}
	}
	if len(candidates) == 0 {
		legacy := strings.Trim(strings.ToLower(legacyTarget), ".")
		if legacy == "" {
			return errors.New("no accepted CNAME targets supplied")
		}
		candidates = append(candidates, legacy)
	}
	for _, expected := range candidates {
		if strings.HasSuffix(target, expected) {
			return nil
		}
	}
	return fmt.Errorf("%w (got %q, expected suffix from %v)", errBYOCNAMEMismatch, target, candidates)
}
