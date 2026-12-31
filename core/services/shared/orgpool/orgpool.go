// Package orgpool holds the pool of domains this installation gives to customer
// Organizations: the one answer to "under which domains can an address be made
// here?".
//
// The storefront offers the pool, the tenant service refuses an order outside
// it, the domain service judges a subdomain by it and the provisioning service
// makes the address in it. All of them read the same two settings through this
// package, so the address a customer is sold is the address he gets.
//
// A domain outside the pool is REFUSED, never replaced by another one: an
// address that changes without a word is a broken order.
package orgpool

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// The settings the chart gives to every service that judges an address.
const (
	// EnvParentDomain names the pool's first domain: the one an Organization
	// without a choice gets.
	EnvParentDomain = "TENANT_PARENT_DOMAIN"
	// EnvPoolDomains lists the pool's domains, separated by commas.
	EnvPoolDomains = "TENANT_POOL_DOMAINS"
)

// ErrNotServed marks the refusal of a domain outside the pool. The error's text
// is a sentence for the customer.
var ErrNotServed = errors.New("domain is not in the installation's pool")

type notServedError struct{ reason string }

func (e notServedError) Error() string        { return e.reason }
func (e notServedError) Is(target error) bool { return target == ErrNotServed }

// Pool is the ordered list of the domains served here; the first one is the
// default. Build it with New or FromEnv: both normalize the names.
type Pool []string

// New returns the pool of the default domain (may be empty) and the others,
// normalized, without empty names and without repeats.
func New(first string, others ...string) Pool {
	pool := Pool{}
	seen := map[string]bool{}
	for _, name := range append([]string{first}, others...) {
		domain := Normalize(name)
		if domain == "" || seen[domain] {
			continue
		}
		seen[domain] = true
		pool = append(pool, domain)
	}
	return pool
}

// FromEnv reads the pool from the service's settings.
func FromEnv() Pool {
	return New(os.Getenv(EnvParentDomain), strings.Split(os.Getenv(EnvPoolDomains), ",")...)
}

// Normalize lowercases a domain and drops spaces around it and the leading dot
// the storefront writes in front of it.
func Normalize(domain string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(domain)), ".")
}

// Default is the domain of an Organization without a choice; "" when the pool
// is empty.
func (p Pool) Default() string {
	if len(p) == 0 {
		return ""
	}
	return p[0]
}

// Serves tells whether an address can be made under the domain.
func (p Pool) Serves(domain string) bool {
	domain = Normalize(domain)
	for _, served := range p {
		if domain != "" && served == domain {
			return true
		}
	}
	return false
}

// Resolve returns the domain an Organization's address is made in: the chosen
// one, or the default when none was chosen. A chosen domain outside the pool is
// an error (ErrNotServed) that names the domains to choose from, and so is no
// choice in an empty pool: a domain that is returned is never empty.
func (p Pool) Resolve(chosen string) (string, error) {
	domain := Normalize(chosen)
	if domain == "" && len(p) == 0 {
		return "", notServedError{"An address cannot be made here: this installation offers no domains."}
	}
	if domain == "" {
		return p.Default(), nil
	}
	if p.Serves(domain) {
		return domain, nil
	}
	if len(p) == 0 {
		return "", notServedError{fmt.Sprintf("Addresses under %q cannot be made here: this installation offers no domains.", domain)}
	}
	return "", notServedError{fmt.Sprintf("Addresses under %q cannot be made here. Choose one of: %s.", domain, strings.Join(p, ", "))}
}
